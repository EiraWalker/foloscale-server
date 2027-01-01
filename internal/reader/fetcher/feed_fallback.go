// SPDX-License-Identifier: Apache-2.0
package fetcher

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"miniflux.app/v2/internal/rsshub"
)

type FeedTarget = rsshub.FetchTarget

type importTraceKey struct{}

type importTrace struct {
	jobID    string
	position int64
}

func WithImportTrace(ctx context.Context, jobID string, position int64) context.Context {
	return context.WithValue(ctx, importTraceKey{}, importTrace{jobID, position})
}

type FeedFailure struct {
	Code       string
	Retryable  bool
	RetryAfter time.Duration
}

func (e FeedFailure) Error() string { return e.Code }

func FeedFetchFailure(err error, status int) FeedFailure {
	var f FeedFailure
	var n net.Error
	var verify *tls.CertificateVerificationError
	switch {
	case errors.As(err, &f):
		return f
	case errors.Is(err, ErrPrivateNetworkHost), errors.Is(err, ErrFoloScope):
		return FeedFailure{Code: "destination_blocked", Retryable: false}
	case errors.As(err, &verify):
		return FeedFailure{Code: "tls"}
	case errors.Is(err, context.Canceled):
		return FeedFailure{Code: "canceled", Retryable: false}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &n) && n.Timeout(), status == 408, status == 504:
		return FeedFailure{Code: "timeout", Retryable: true}
	case status == 429:
		return FeedFailure{Code: "rate_limited", Retryable: true}
	case status == 500 || status == 502 || status == 503:
		return FeedFailure{Code: "upstream", Retryable: true}
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ENETUNREACH), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return FeedFailure{Code: "connection", Retryable: true}
	case status == 401 || status == 403:
		return FeedFailure{Code: "authentication", Retryable: false}
	case status >= 400:
		return FeedFailure{Code: fmt.Sprintf("http_%d", status), Retryable: false}
	default:
		return FeedFailure{Code: "invalid_feed", Retryable: false}
	}
}

func BoundedEnv(key string, fallback, upper int) int {
	v, err := strconv.Atoi(os.Getenv(key))
	if err != nil || v < 1 || v > upper {
		return fallback
	}
	return v
}

func FeedHostLimit() int { return BoundedEnv("FOLO_FETCH_HOST_LIMIT", 2, 16) }

type hostGate struct {
	slots chan struct{}
	refs  int
}

var feedHosts = struct {
	sync.Mutex
	byHost map[string]*hostGate
}{byHost: make(map[string]*hostGate)}

func acquireHost(ctx context.Context, host string) (func(), error) {
	feedHosts.Lock()
	gate := feedHosts.byHost[host]
	if gate == nil {
		gate = &hostGate{slots: make(chan struct{}, FeedHostLimit())}
		feedHosts.byHost[host] = gate
	}
	gate.refs++
	feedHosts.Unlock()
	release := func() {
		feedHosts.Lock()
		defer feedHosts.Unlock()
		gate.refs--
		if gate.refs == 0 {
			delete(feedHosts.byHost, host)
		}
	}
	select {
	case gate.slots <- struct{}{}:
		return func() { <-gate.slots; release() }, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}

type feedBody struct {
	io.ReadCloser
	release func()
	once    sync.Once
}

func (b *feedBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

// FetchFeed uses the regular guarded transport for every attempt. The returned
// response must be closed to release the host slot and request deadline.
func (r *RequestBuilder) FetchFeed(ctx context.Context, targets []FeedTarget, retry func()) (*http.Response, error) {
	return r.FetchFeedChecked(ctx, targets, retry, nil)
}

// FetchFeedChecked also bounds body reads and lets a provider-specific parser
// reject a response before the next configured provider is attempted.
func (r *RequestBuilder) FetchFeedChecked(ctx context.Context, targets []FeedTarget, retry func(), check func(*http.Response) error) (*http.Response, error) {
	if len(targets) == 0 {
		return nil, FeedFailure{Code: "destination_blocked", Retryable: false}
	}
	total, cancel := context.WithTimeout(ctx, time.Duration(BoundedEnv("FOLO_FETCH_TOTAL_SECONDS", 20, 60))*time.Second)
	logger := slog.Default()
	if trace, ok := ctx.Value(importTraceKey{}).(importTrace); ok {
		logger = logger.With("import_job", trace.jobID, "position", trace.position)
	}
	attemptTimeout := time.Duration(BoundedEnv("FOLO_FETCH_ATTEMPT_SECONDS", 5, 30)) * time.Second
	var plan []struct {
		target   FeedTarget
		strategy string
	}
	// Try configured instances before any proxy override. Reserve space for a
	// policy change if the operator configured one.
	maxAttempts := BoundedEnv("FOLO_FETCH_MAX_ATTEMPTS", 4, 8)
	useProxy := os.Getenv("FOLO_FETCH_PROXY_FALLBACK") == "1" && r.feedProxyURL == ""
	useDirect := os.Getenv("FOLO_FETCH_DIRECT_FALLBACK") == "1" && r.feedProxyURL == ""
	reserve := 0
	if useProxy && (r.clientProxyURL != nil || r.proxyRotator != nil && r.proxyRotator.HasProxies()) {
		reserve++
	}
	if useDirect {
		reserve++
	}
	for _, t := range targets[:min(len(targets), max(1, maxAttempts-reserve))] {
		plan = append(plan, struct {
			target   FeedTarget
			strategy string
		}{t, "configured"})
	}
	if useProxy && r.clientProxyURL != nil && !r.useClientProxy {
		plan = append(plan, struct {
			target   FeedTarget
			strategy string
		}{targets[0], "application_proxy"})
	} else if useProxy && r.proxyRotator != nil && r.proxyRotator.HasProxies() {
		plan = append(plan, struct {
			target   FeedTarget
			strategy string
		}{targets[0], "rotating_proxy"})
	}
	if useDirect {
		plan = append(plan, struct {
			target   FeedTarget
			strategy string
		}{targets[0], "direct"})
	}
	var failure FeedFailure
	var retryableProviderFailure FeedFailure
	var retryableProviderURL string
	var reasons []string
	blockedTargets := map[string]bool{}
	seen := map[string]bool{}
	attempt := 0
	for _, step := range plan {
		if attempt == maxAttempts || total.Err() != nil {
			break
		}
		if blockedTargets[step.target.URL] {
			continue
		}
		u, err := url.Parse(step.target.URL)
		if err != nil {
			cancel()
			return nil, FeedFailure{Code: "invalid_feed", Retryable: false}
		}
		b := r.Clone()
		b.foloScope = step.target.Scope
		b.strictFeed = true
		if b.foloScope != nil && b.foloScope.Private || step.strategy == "direct" {
			b.directFeed = true
		}
		switch step.strategy {
		case "application_proxy":
			b.useClientProxy = true
		case "rotating_proxy":
			b.useClientProxy = false
		}
		proxy, source, err := b.selectedProxy()
		if err != nil {
			cancel()
			return nil, FeedFailure{Code: "invalid_feed", Retryable: false}
		}
		b.fixedProxy, b.fixedSource, b.proxyFixed = proxy, source, true
		identity := step.target.URL
		if proxy != nil && !b.directFeed {
			identity += "\n" + proxy.String()
		} else if !b.directFeed {
			identity += "\nenvironment"
		}
		if seen[identity] {
			continue
		}
		seen[identity] = true
		if attempt > 0 && retry != nil {
			retry()
		}
		attempt++
		if step.target.URL != targets[0].URL {
			b.headers.Del("If-None-Match")
			b.headers.Del("If-Modified-Since")
			b.headers.Del("Cookie")
			b.headers.Del("Authorization")
			b.cookie, b.basicAuth = "", ""
		}
		release, err := acquireHost(total, u.Hostname())
		if err != nil {
			failure = FeedFetchFailure(err, 0)
			break
		}
		start := time.Now()
		attemptLog := logger.With("attempt", attempt, "route", routeKind(step.target), "strategy", step.strategy, "target_host", u.Hostname())
		run, stop := context.WithTimeout(total, attemptTimeout)
		b.WithContext(run)
		b.clientTimeout = 0 // attempt and total contexts also cover body reads
		response, err := b.ExecuteRequest(step.target.URL)
		status := 0
		if response != nil {
			status = response.StatusCode
		}
		if err == nil && status < 400 && check != nil {
			err = check(response)
		}
		if err == nil && status < 400 {
			attemptLog.InfoContext(ctx, "Feed attempt completed", "status", status, "duration_ms", time.Since(start).Milliseconds())
			response.Body = &feedBody{ReadCloser: response.Body, release: func() { stop(); release(); cancel() }}
			return response, nil
		}
		failure = FeedFetchFailure(err, status)
		if status == http.StatusTooManyRequests {
			failure.RetryAfter = NewResponseHandler(response, nil).ParseRetryDelay()
		}
		isRSSHub := step.target.Scope != nil && step.target.Scope.RSSHub
		providerRejected := isRSSHub && (failure.Code == "authentication" || failure.Code == "invalid_feed" ||
			failure.Code == "http_404" || failure.Code == "http_410")
		if isRSSHub && failure.Retryable && !retryableProviderFailure.Retryable {
			retryableProviderFailure, retryableProviderURL = failure, step.target.URL
		}
		reason := failure.Code
		if status >= 400 {
			reason = fmt.Sprintf("HTTP %d", status)
		}
		reasons = append(reasons, reason)
		release()
		stop()
		if response != nil {
			response.Body.Close()
		}
		attemptLog.InfoContext(ctx, "Feed attempt failed", "status", status, "duration_ms", time.Since(start).Milliseconds(), "reason", failure.Code)
		if !failure.Retryable {
			// Authentication and provider-specific errors may be resolved by a
			// different *configured* instance, never by another proxy to the same URL.
			if providerRejected {
				blockedTargets[step.target.URL] = true
				// A different provider's rejection cannot make an earlier
				// temporary failure permanent.
				if retryableProviderFailure.Retryable && step.target.URL != retryableProviderURL {
					failure = retryableProviderFailure
				}
			} else {
				break
			}
		}
	}
	if total.Err() != nil {
		failure = FeedFetchFailure(total.Err(), 0)
	}
	cancel()
	logger.WarnContext(ctx, "Feed fetch exhausted", "attempts", attempt, "reason", failure.Code)
	if len(reasons) == 0 {
		return nil, failure
	}
	return nil, fmt.Errorf("%w (%s)", failure, strings.Join(reasons, "; "))
}

func routeKind(target FeedTarget) string {
	if target.Scope != nil && target.Scope.RSSHub {
		return "rsshub"
	}
	return "rss"
}
