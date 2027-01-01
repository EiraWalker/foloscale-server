// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mediaproxy // import "miniflux.app/v2/internal/mediaproxy"

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"

	"miniflux.app/v2/internal/config"
)

// SignedURLParts encodes a remote URL and signs it for one proxy route.
// A nonempty purpose keeps specialized proxy routes separate from Miniflux's
// existing proxy and from each other.
func SignedURLParts(mediaURL, purpose string) (digest, encodedURL string) {
	payload := []byte(mediaURL)
	return base64.URLEncoding.EncodeToString(signURL(payload, purpose)), base64.URLEncoding.EncodeToString(payload)
}

// VerifyURLParts decodes and authenticates the URL for the supplied purpose.
func VerifyURLParts(digest, encodedURL, purpose string) (string, bool) {
	provided, err := base64.URLEncoding.DecodeString(digest)
	if err != nil {
		return "", false
	}
	payload, err := base64.URLEncoding.DecodeString(encodedURL)
	if err != nil || !hmac.Equal(provided, signURL(payload, purpose)) {
		return "", false
	}
	return string(payload), true
}

func signURL(payload []byte, purpose string) []byte {
	mac := hmac.New(sha256.New, config.Opts.MediaProxyPrivateKey())
	if purpose != "" {
		mac.Write([]byte(purpose))
		mac.Write([]byte{0})
	}
	mac.Write(payload)
	return mac.Sum(nil)
}

func ProxifyRelativeURL(mediaURL string) string {
	if mediaURL == "" {
		return ""
	}

	if customProxyURL := config.Opts.MediaCustomProxyURL(); customProxyURL != nil {
		return proxifyURLWithCustomProxy(mediaURL, customProxyURL)
	}

	// Preserve the configured base path so proxied URLs still work when Miniflux is served from a subfolder.
	digest, encodedURL := SignedURLParts(mediaURL, "")
	return fmt.Sprintf("%s/proxy/%s/%s", config.Opts.BasePath(), digest, encodedURL)
}

func ProxifyAbsoluteURL(mediaURL string) string {
	if mediaURL == "" {
		return ""
	}

	if customProxyURL := config.Opts.MediaCustomProxyURL(); customProxyURL != nil {
		return proxifyURLWithCustomProxy(mediaURL, customProxyURL)
	}

	// Note that the proxyified URL is relative to the root URL.
	proxifiedUrl := ProxifyRelativeURL(mediaURL)
	absoluteURL, err := url.JoinPath(config.Opts.RootURL(), proxifiedUrl)
	if err != nil {
		return mediaURL
	}

	return absoluteURL
}

func proxifyURLWithCustomProxy(mediaURL string, customProxyURL *url.URL) string {
	if customProxyURL == nil {
		return mediaURL
	}

	absoluteURL := customProxyURL.JoinPath(base64.URLEncoding.EncodeToString([]byte(mediaURL)))
	return absoluteURL.String()
}
