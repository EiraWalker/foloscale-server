// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"encoding/xml"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"miniflux.app/v2/internal/locale"
	"miniflux.app/v2/internal/rsshub"
)

func TestLegacyFeedWritesCheckBrowserOrigin(t *testing.T) {
	t.Setenv("FOLO_SECURE_COOKIE", "0")
	t.Setenv("FOLO_WEB_ORIGINS", "http://trusted.example")
	handler := New(nil)
	for _, test := range []struct {
		name, path, site, origin string
		status                   int
	}{
		{"trailing slash", "/feeds/reset/", "cross-site", "", http.StatusForbidden},
		{"sibling origin", "/feeds/refresh", "same-site", "", http.StatusForbidden},
		{"unknown origin", "/feeds/reset", "", "http://untrusted.example", http.StatusForbidden},
		{"trusted origin reaches authentication", "/feeds/refresh", "cross-site", "http://trusted.example", http.StatusUnauthorized},
		{"same origin reaches authentication", "/feeds/reset", "same-origin", "", http.StatusUnauthorized},
		{"command line reaches authentication", "/feeds/reset", "", "", http.StatusUnauthorized},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://feeds.example"+test.path, nil)
			request.Header.Set("Sec-Fetch-Site", test.site)
			request.Header.Set("Origin", test.origin)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.status {
				t.Fatalf("expected HTTP %d, got %d", test.status, response.Code)
			}
		})
	}
}

const fixtureCatalog = `{
  "bilibili":{"name":"Bilibili","url":"https://www.bilibili.com","routes":{
    "/user/video/:uid/:embed?":{"name":"Videos","view":3,"categories":["social-media"],
      "parameters":{"uid":"Account ID","embed":{"description":"Optional embed flag"}},
      "radar":[{"source":["space.bilibili.com/:uid"],"target":"/user/video/:uid"}]}
  }},
  "twitter":{"name":"X","url":"https://x.com","routes":{
    "/user/:id/:parameters?":{"name":"Timeline","categories":["social-media"],
      "radar":[{"source":["x.com/:id","twitter.com/:id"]}]},
    "/search/:keyword":{"name":"Search","radar":[{"source":["x.com/search?q=:keyword"]}]}
  }},
  "example":{"name":"Example","routes":{
    "/post/:id":{"path":["/post/:id","/article/:id"],"name":"Example",
      "radar":[{"source":["www.example.org/post/:id{[0-9]+}/:mode?"]}]},
    "/fragment/:id":{"name":"Fragment","radar":[{"source":["example.org/#item/:id"]}]}
  }}
}`

func TestRadarCatalog(t *testing.T) {
	routes, err := parseCatalog([]byte(fixtureCatalog))
	if err != nil {
		t.Fatal(err)
	}
	video := routes["bilibili"].Routes["/bilibili/user/video/:uid/:embed?"]
	if video.Parameters["embed"] != "Optional embed flag" || video.View == nil || *video.View != 3 {
		t.Fatalf("Lost Bilibili metadata: %+v", video)
	}
	for page, want := range map[string]string{
		"https://space.bilibili.com/946974/":  "rsshub://bilibili/user/video/946974",
		"https://twitter.com/openai":          "rsshub://twitter/user/openai",
		"https://x.com/search?q=public%20rss": "rsshub://twitter/search/public%20rss",
		"https://example.org/post/7":          "rsshub://example/post/7",
		"https://example.org/#item/42":        "rsshub://example/fragment/42",
	} {
		address, _ := url.Parse(page)
		matches := homepageRoutes(routes, address)
		found := false
		for _, match := range matches {
			found = found || match["url"] == want
		}
		if !found {
			t.Errorf("%s: expected %s in %#v", page, want, matches)
		}
	}
	for _, page := range []string{"https://space.bilibili.com.example.org/946974", "https://example.org/post/non-numeric"} {
		address, _ := url.Parse(page)
		if matches := homepageRoutes(routes, address); len(matches) != 0 {
			t.Errorf("%s: unexpected route match %v", page, matches)
		}
	}
}

func TestLogicalAddressStripsCredentialParameters(t *testing.T) {
	logical, err := rsshub.Logical("rsshub://browser/item/31?flag=1&KEY=secret&code=secret")
	if err != nil || logical != "rsshub://browser/item/31?flag=1" {
		t.Fatalf("unexpected RSSHub address %q, %v", logical, err)
	}
}

func TestOPMLPreservesViewAndCategory(t *testing.T) {
	items, err := readOPML(xml.NewDecoder(strings.NewReader(`
<opml version="2.0"><body><outline text="Videos"><outline title="Title"
  xmlUrl="rsshub://bilibili/user/video/946974?key=secret" foloCategory="Creators"
  foloView="3" foloPrivate="true" foloHidden="true"/></outline></body></opml>`)), "user")
	if err != nil || len(items) != 1 {
		t.Fatalf("unexpected OPML result %v, %v", items, err)
	}
	item := items[0]
	if item.View != 3 || optional(item.Category) != "Creators" || !yes(item.Private) ||
		!yes(item.Hidden) || item.URL != "rsshub://bilibili/user/video/946974" {
		t.Fatalf("unexpected OPML metadata: %+v", item)
	}
}

func TestFeedFailureKeepsUpstreamCredentialsPrivate(t *testing.T) {
	for key, expected := range map[string]int{
		"error.http_forbidden":          422,
		"error.http_resource_not_found": 404,
		"error.http_too_many_requests":  429,
		"error.http_gateway_timeout":    504,
	} {
		var actual problem
		err := feedFailure(locale.NewLocalizedErrorWrapper(errors.New("synthetic upstream secret"), key))
		if !errors.As(err, &actual) || actual.status != expected || strings.Contains(actual.message, "synthetic upstream secret") {
			t.Errorf("%s returned %v", key, err)
		}
	}
}
