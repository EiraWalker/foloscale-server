// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package rsshub

import (
	"errors"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const Prefix = "rsshub://"
const PublicBase = "https://rsshub.app/"

type FetchTarget struct {
	URL   string
	Scope *Scope
}

// PublicLogical accepts only the official HTTPS RSSHub origin.
func PublicLogical(u *url.URL) (string, bool) {
	if u.Scheme != "https" || u.Host != "rsshub.app" || u.Path == "/" {
		return "", false
	}
	address := Prefix + strings.TrimPrefix(u.EscapedPath(), "/")
	if u.RawQuery != "" {
		address += "?" + u.RawQuery
	}
	logical, err := Logical(address)
	return logical, err == nil
}

var namespace = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type Scope struct {
	Base    *url.URL
	Key     string
	Private bool
	RSSHub  bool
}

func HTTPURL(value string) (*url.URL, error) {
	if len(value) > 4096 || strings.Contains(value, "\\") || strings.IndexFunc(value, func(r rune) bool { return r <= 32 || r == 127 }) >= 0 {
		return nil, errors.New("invalid HTTP URL")
	}
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("invalid HTTP URL")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if port := u.Port(); port != "" && (u.Scheme != "https" || port != "443") && (u.Scheme != "http" || port != "80") {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	u.Host = host
	u.Fragment, u.RawFragment = "", ""
	if u.Path == "" {
		u.Path = "/"
	}
	return u, nil
}
func Base(value string) (*url.URL, error) {
	u, err := HTTPURL(strings.TrimSpace(value))
	if err != nil {
		return nil, err
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(value, "#") || strings.ContainsAny(u.EscapedPath(), "%") ||
		!safePath(u) || strings.Contains(u.Path, "//") {
		return nil, errors.New("expected a clean base URL")
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/"
	return u, nil
}
func safePath(u *url.URL) bool {
	raw := strings.ToLower(u.EscapedPath())
	for _, bad := range []string{"%2f", "%5c", "%25", "%2e", "%00"} {
		if strings.Contains(raw, bad) {
			return false
		}
	}
	for _, piece := range strings.Split(u.Path, "/") {
		if piece == "." || piece == ".." {
			return false
		}
	}
	return !strings.Contains(u.Path, "\\")
}
func Within(target, base *url.URL) bool {
	u, err := HTTPURL(target.String())
	return err == nil && u.Scheme == base.Scheme && u.Host == base.Host && safePath(u) &&
		(strings.HasPrefix(u.Path, base.Path) || u.Path == strings.TrimSuffix(base.Path, "/"))
}
func trusted(target *url.URL, env string) bool {
	for _, item := range strings.Split(os.Getenv(env), ",") {
		base, err := Base(item)
		if err == nil && Within(target, base) {
			return true
		}
	}
	return false
}
func InstanceScope(base *url.URL, key string) (*Scope, error) {
	private := trusted(base, "FOLO_TRUSTED_RSSHUB_BASES")
	if base.Scheme != "https" && !private {
		return nil, errors.New("RSSHub requires HTTPS or an explicitly trusted base")
	}
	return &Scope{Base: base, Key: key, Private: private, RSSHub: true}, nil
}
func OrdinaryScope(target *url.URL) *Scope {
	for _, item := range strings.Split(os.Getenv("FOLO_TRUSTED_FEED_BASES"), ",") {
		base, err := Base(item)
		if err == nil && Within(target, base) {
			return &Scope{Base: base, Private: true}
		}
	}
	return nil
}
func Logical(value string) (string, error) {
	if len(value) > 4096 || !strings.HasPrefix(strings.ToLower(value), Prefix) ||
		strings.ContainsAny(value, "#\\") || strings.IndexFunc(value, func(r rune) bool { return r <= 32 || r == 127 }) >= 0 {
		return "", errors.New("invalid RSSHub URL")
	}
	raw := value[len(Prefix):]
	path, _, _ := strings.Cut(raw, "?")
	parts := strings.Split(path, "/")
	if !namespace.MatchString(parts[0]) {
		return "", errors.New("invalid RSSHub namespace")
	}
	for _, segment := range parts {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "." || decoded == ".." || strings.ContainsAny(decoded, "/\\%") ||
			strings.IndexFunc(decoded, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
			return "", errors.New("invalid RSSHub path")
		}
	}
	_, query, hasQuery := strings.Cut(raw, "?")
	if hasQuery {
		values, err := url.ParseQuery(query)
		if err != nil {
			return "", errors.New("invalid RSSHub query")
		}
		for name := range values {
			switch strings.ToLower(name) {
			case "key", "code", "token", "access_key", "access_token", "api_key", "apikey", "authorization", "auth", "cookie", "password", "secret":
				delete(values, name)
			}
		}
		if canonical := values.Encode(); canonical != "" {
			return Prefix + path + "?" + canonical, nil
		}
	}
	return Prefix + path, nil
}
func Resolve(logical string, base *url.URL) (*url.URL, error) {
	parsed, err := Logical(logical)
	if err != nil {
		return nil, err
	}
	target := *base
	path, query, hasQuery := strings.Cut(parsed[len(Prefix):], "?")
	target.RawPath = base.EscapedPath() + path
	target.Path, err = url.PathUnescape(target.RawPath)
	if err != nil {
		return nil, err
	}
	target.RawQuery = query
	target.ForceQuery = hasQuery
	params := target.Query()
	if params.Has("key") {
		params.Del("key")
		target.RawQuery = params.Encode()
	}
	return HTTPURL(target.String())
}
