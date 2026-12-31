// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	_ "embed"
	"net/http"
	"os"
	"path"
	"strings"
)

//go:embed connect.html
var connectHTML []byte

func connectPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	_, _ = w.Write(connectHTML)
}

// WebHost reserves a dedicated hostname for Folo's SPA. The normal Miniflux
// hostname and its native routing remain available.
func WebHost(next, api http.Handler) http.Handler {
	assets := os.Getenv("FOLO_WEB_DIR")
	hosts := map[string]bool{}
	for _, host := range strings.Split(os.Getenv("FOLO_WEB_HOSTS"), ",") {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			hosts[host] = true
		}
	}
	apiHosts := map[string]bool{}
	for _, host := range strings.Split(os.Getenv("FOLO_API_HOSTS"), ",") {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			apiHosts[host] = true
		}
	}
	files := http.FileServer(http.Dir(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if !hosts[host] && !apiHosts[host] || strings.HasPrefix(r.URL.Path, "/folo/") ||
			strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/feed-icon/") ||
			r.URL.Path == "/readyz" || r.URL.Path == "/readiness" {
			next.ServeHTTP(w, r)
			return
		}
		if !hosts[host] || strings.HasPrefix(r.URL.Path, "/better-auth/") || r.Method == http.MethodOptions ||
			!strings.Contains(r.Header.Get("Accept"), "text/html") &&
				(path.Ext(r.URL.Path) == "" || r.Method != http.MethodGet) {
			api.ServeHTTP(w, r)
			return
		}
		if assets == "" {
			http.Error(w, "Folo Web assets are unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/folo/connect", http.StatusFound)
			return
		}
		name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
		if file, err := http.Dir(assets).Open(name); err == nil {
			info, err := file.Stat()
			file.Close()
			if err == nil && !info.IsDir() {
				files.ServeHTTP(w, r)
				return
			}
		}
		if path.Ext(name) != "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		file, err := http.Dir(assets).Open("index.html")
		if err != nil {
			http.Error(w, "Folo Web assets are unavailable", http.StatusServiceUnavailable)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			http.Error(w, "Folo Web assets are unavailable", http.StatusServiceUnavailable)
			return
		}
		http.ServeContent(w, r, "index.html", info.ModTime(), file)
	})
}
