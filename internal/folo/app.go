// SPDX-FileCopyrightText: Copyright The Miniflux Authors. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package folo

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"miniflux.app/v2/internal/config"
	"miniflux.app/v2/internal/model"
	"miniflux.app/v2/internal/storage"
)

type obj map[string]any
type problem struct {
	status  int
	message string
}

func (p problem) Error() string            { return p.message }
func bad(status int, message string) error { return problem{status, message} }
func wire(w http.ResponseWriter, value any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(value)
}
func data(w http.ResponseWriter, value any) error { return wire(w, obj{"code": 0, "data": value}) }
func success(w http.ResponseWriter) error         { return wire(w, obj{"code": 0}) }
func writeProblem(w http.ResponseWriter, err error) {
	var p problem
	if !errors.As(err, &p) {
		slog.Error("Folo API request failed", "error_type", strconv.QuoteToASCII(errorKind(err)))
		p = problem{500, "Internal server error"}
	}
	code := p.status
	if code == 422 {
		code = 3
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(p.status)
	_ = wire(w, obj{"code": code, "message": p.message})
}
func errorKind(err error) string {
	type coded interface{ SQLState() string }
	var sqlErr coded
	if errors.As(err, &sqlErr) {
		return sqlErr.SQLState()
	}
	return "request or storage error"
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if r.ContentLength > 1<<20 {
		return bad(413, "Request is too large")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	if err := d.Decode(v); err != nil {
		return bad(422, "Invalid JSON request")
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return bad(422, "Invalid JSON request")
	}
	return nil
}

type server struct {
	importsDone   <-chan struct{}
	store         *storage.Storage
	mux           *http.ServeMux
	quota         int
	secure        bool
	origins       map[string]bool
	lock          sync.Mutex
	authMu        sync.Mutex
	authAttempts  map[string]int
	authWindow    time.Time
	authSlots     chan struct{}
	upstreamSlots chan struct{}
	catalogs      map[string]catalogSnapshot
	catalogMu     sync.Mutex
}
type endpoint func(http.ResponseWriter, *http.Request) error
type userKey struct{}

func uid(r *http.Request) int64 { return r.Context().Value(userKey{}).(int64) }
func newServer(store *storage.Storage) *server {
	limit, err := strconv.Atoi(os.Getenv("FOLO_SUBSCRIPTION_LIMIT"))
	if err != nil || limit < 1 {
		limit = 500
	}
	s := &server{store: store, mux: http.NewServeMux(), quota: limit, secure: os.Getenv("FOLO_SECURE_COOKIE") == "1",
		origins: make(map[string]bool), authAttempts: make(map[string]int), authSlots: make(chan struct{}, 4), upstreamSlots: make(chan struct{}, 12)}
	for _, origin := range strings.Split(os.Getenv("FOLO_WEB_ORIGINS"), ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			s.origins[origin] = true
		}
	}
	s.catalogs = make(map[string]catalogSnapshot)
	return s
}
func (s *server) add(pattern string, authenticated bool, fn endpoint) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if authenticated {
			session, err := s.session(r)
			if err != nil {
				writeProblem(w, err)
				return
			}
			if session == nil {
				writeProblem(w, bad(401, "Local session expired or missing. Reconnect to your FoloScale server."))
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), userKey{}, session.UserID))
		}
		if needsUpstreamSlot(pattern) {
			select {
			case s.upstreamSlots <- struct{}{}:
				defer func() { <-s.upstreamSlots }()
			default:
				writeProblem(w, bad(429, "The server is busy fetching feeds. Try again shortly."))
				return
			}
		}
		if err := fn(w, r); err != nil {
			writeProblem(w, err)
		}
	})
}
func needsUpstreamSlot(pattern string) bool {
	switch pattern {
	case "POST /discover", "GET /feeds", "GET /feeds/refresh", "GET /feeds/reset",
		"GET /discover/rsshub", "GET /discover/rsshub/route", "GET /discover/rsshub-analytics",
		"POST /rsshub", "GET /rsshub/check", "GET /entries/readability":
		return true
	default:
		return false
	}
}

func New(store *storage.Storage) http.Handler {
	return NewWithContext(context.Background(), store)
}

func NewWithContext(ctx context.Context, store *storage.Storage) http.Handler {
	s := newServer(store)
	s.add("GET /healthz", false, func(w http.ResponseWriter, r *http.Request) error {
		if err := store.Ping(); err != nil {
			return bad(503, "Database unavailable")
		}
		return wire(w, obj{"service": "foloscale", "status": "ok"})
	})
	s.mux.HandleFunc("GET /connect", connectPage)
	s.add("GET /status/configs", false, func(w http.ResponseWriter, r *http.Request) error {
		return data(w, obj{"mode": "self-hosted", "capabilities": obj{
			"localPassword": !config.Opts.DisableLocalAuth(), "apiKeyAuthentication": config.Opts.HasAPI(),
			"rss": true, "rsshub": true, "rsshubCatalog": true, "rsshubInstances": true,
			"opml": true, "categories": true, "feedRefresh": true, "feedReset": true,
			"sync": true, "settings": true, "readability": true, "imageProxy": true,
			"notificationsView": true, "pushDelivery": false, "officialAccounts": false,
		}, "subscriptionLimit": s.quota})
	})
	s.add("GET /better-auth/get-session", false, s.getSession)
	s.add("GET /whoami", false, s.getSession)
	s.add("POST /better-auth/sign-in/email", false, s.signIn)
	s.add("POST /better-auth/sign-in/api-key", false, s.signInWithAPIKey)
	s.add("POST /better-auth/sign-out", false, s.signOut)
	s.add("GET /better-auth/get-providers", false, func(w http.ResponseWriter, r *http.Request) error {
		return wire(w, obj{"credential": obj{"id": "credential", "name": "Miniflux username", "color": "", "icon": "", "icon64": ""}})
	})
	for _, path := range []string{"GET /inboxes/list", "GET /trending/feeds", "GET /actions"} {
		s.add(path, true, func(w http.ResponseWriter, r *http.Request) error { return data(w, []any{}) })
	}
	s.registerSync()
	s.registerFeeds()
	s.registerManagement()
	s.registerEntries()
	s.add("GET /media/image/{digest}/{resource}", false, imageProxy)
	s.add("PUT /entries/media-progress", true, s.saveMediaProgress)
	s.registerRSSHub()
	s.registerOPML()
	s.registerImportJobs()
	if store != nil {
		s.importsDone = s.runImports(ctx)
	}
	return s
}
func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.URL.Path != "/" {
		r.URL.Path = strings.TrimRight(r.URL.Path, "/")
	}
	origin := r.Header.Get("Origin")
	scheme := "http"
	if r.TLS != nil || s.secure {
		scheme = "https"
	}
	known := origin != "" && (s.origins[origin] || origin == scheme+"://"+r.Host)
	if r.URL.Path == "/healthz" && r.Method == "GET" {
		w.Header().Set("Access-Control-Allow-Origin", "*")
	} else if known {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Add("Vary", "Origin")
	}
	if r.Method == "OPTIONS" {
		if !known {
			writeProblem(w, bad(403, "Origin is not allowed"))
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", r.Header.Get("Access-Control-Request-Headers"))
		w.Header().Add("Vary", "Access-Control-Request-Headers")
		w.WriteHeader(204)
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" && origin != "" && !known {
		writeProblem(w, bad(403, "Origin is not allowed"))
		return
	}
	if (r.URL.Path == "/feeds/refresh" || r.URL.Path == "/feeds/reset") && !known {
		// These legacy GET endpoints write state. Sibling sites also require an explicit origin.
		site := r.Header.Get("Sec-Fetch-Site")
		if origin != "" || site == "same-site" || site == "cross-site" {
			writeProblem(w, bad(403, "Origin is not allowed"))
			return
		}
	}
	_, pattern := s.mux.Handler(r)
	if pattern == "" {
		writeProblem(w, bad(404, "Route not implemented"))
		return
	}
	s.mux.ServeHTTP(w, r)
}

// Folo checks timestamps encoded in IDs before issuing a detail request. Native
// Miniflux primary keys are mapped reversibly into distinct valid ID ranges.
const wireStep int64 = 1 << 40
const wireBase int64 = (1735689600000 - 1712546615000) << 22
const (
	userKind    = 1
	feedKind    = 2
	entryKind   = 3
	hubKind     = 4
	sessionKind = 5
)

func idOf(kind int, v int64) string { return strconv.FormatInt(wireBase+int64(kind)*wireStep+v, 10) }
func readID(kind int, value string) (int64, error) {
	v, err := strconv.ParseInt(value, 10, 64)
	v -= wireBase + int64(kind)*wireStep
	if err != nil || v <= 0 || v >= wireStep {
		return 0, bad(404, "Object not found")
	}
	return v, nil
}
func integer(r *http.Request, key string, fallback, lower, upper int) (int, error) {
	value := r.URL.Query().Get(key)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < lower || n > upper {
		return 0, bad(422, "Invalid "+key)
	}
	return n, nil
}
func iso(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
func nullString(text string) any {
	if text == "" {
		return nil
	}
	return text
}
func optional(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

const cookieSuffix = "better-auth.session_token"

var tokenPattern = regexp.MustCompile(`^fs_[A-Za-z0-9_-]{43}$`)

func (s *server) cookieName(r *http.Request) string {
	if s.secure || r.TLS != nil {
		return "__Secure-" + cookieSuffix
	}
	return cookieSuffix
}

const sessionLifetime = 7 * 24 * time.Hour

func (s *server) cookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(r), Value: token, Path: "/", MaxAge: maxAge,
		Secure: s.secure || r.TLS != nil, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}
func (s *server) sessionToken(r *http.Request) string {
	token := ""
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		scheme, value, ok := strings.Cut(authorization, " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			token = value
		}
	} else if c, err := r.Cookie(s.cookieName(r)); err == nil {
		token = c.Value
	}
	if !tokenPattern.MatchString(token) {
		return ""
	}
	return token
}
func (s *server) session(r *http.Request) (*storage.FoloSession, error) {
	token := s.sessionToken(r)
	if token == "" {
		return nil, nil
	}
	hash := sha256.Sum256([]byte(token))
	return s.store.FoloSession(r.Context(), hash[:])
}
func publicUser(u *model.User) obj {
	return obj{"id": idOf(userKind, u.ID), "email": u.Username, "name": u.Username, "handle": nil, "image": nil, "emailVerified": false, "role": "free"}
}
func (s *server) getSession(w http.ResponseWriter, r *http.Request) error {
	sess, err := s.session(r)
	if err != nil {
		return err
	}
	if sess == nil {
		return wire(w, nil)
	}
	user, err := s.store.UserByID(sess.UserID)
	if err != nil {
		return err
	}
	if user == nil {
		return wire(w, nil)
	}
	// Cookie clients renew at most once a day. An expired session must sign in again.
	if r.Header.Get("Authorization") == "" && time.Until(sess.Expires) < sessionLifetime-24*time.Hour {
		expires, err := s.store.ExtendFoloSession(r.Context(), sess.ID, time.Now().Add(sessionLifetime))
		if err != nil {
			return err
		}
		if expires.IsZero() {
			return wire(w, nil)
		}
		sess.Expires = expires
		s.cookie(w, r, s.sessionToken(r), int(time.Until(expires).Seconds()))
	}
	return wire(w, obj{"code": 0, "user": publicUser(user), "role": "free", "feedSubscriptionLimit": s.quota, "rsshubSubscriptionLimit": nil,
		"session": obj{"id": idOf(sessionKind, sess.ID), "userId": idOf(userKind, sess.UserID), "createdAt": iso(sess.Created), "updatedAt": iso(sess.Expires.Add(-sessionLifetime)), "expiresAt": iso(sess.Expires)}})
}
func (s *server) loginAllowed(name string) bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if time.Now().After(s.authWindow) {
		clear(s.authAttempts)
		s.authWindow = time.Now().Add(time.Minute)
	}
	s.authAttempts[""]++
	if s.authAttempts[""] > 120 {
		return false
	}
	s.authAttempts[name]++
	return s.authAttempts[name] <= 10
}
func (s *server) signIn(w http.ResponseWriter, r *http.Request) error {
	if config.Opts.DisableLocalAuth() {
		return bad(403, "Local password sign-in is disabled")
	}
	var body struct{ Email, Password string }
	if err := decode(w, r, &body); err != nil {
		return err
	}
	name := strings.TrimSpace(body.Email)
	if len(name) < 1 || len(name) > 254 || len(body.Password) < 1 || len(body.Password) > 256 {
		return bad(422, "Enter your local Miniflux username and password")
	}
	if !s.loginAllowed(name) {
		return bad(429, "Try signing in again later")
	}
	select {
	case s.authSlots <- struct{}{}:
		defer func() { <-s.authSlots }()
	default:
		return bad(429, "Try signing in again later")
	}
	if err := s.store.CheckPassword(name, body.Password); err != nil {
		return bad(401, "Invalid username or password")
	}
	user, err := s.store.UserByUsername(name)
	if err != nil {
		return err
	}
	if user == nil {
		return bad(401, "Invalid username or password")
	}
	s.authMu.Lock()
	delete(s.authAttempts, name)
	s.authMu.Unlock()
	return s.createSession(w, r, user)
}

func (s *server) signInWithAPIKey(w http.ResponseWriter, r *http.Request) error {
	if !config.Opts.HasAPI() {
		return bad(403, "Miniflux API access is disabled")
	}
	var body struct{ APIKey string }
	if err := decode(w, r, &body); err != nil {
		return err
	}
	key := strings.TrimSpace(body.APIKey)
	if len(key) < 32 || len(key) > 128 || tokenPattern.MatchString(key) {
		return bad(422, "Enter a Miniflux API key")
	}
	if !s.loginAllowed("api-key") {
		return bad(429, "Try signing in again later")
	}
	user, err := s.store.UserByAPIKey(key)
	if err != nil {
		return err
	}
	if user == nil {
		return bad(401, "Invalid Miniflux API key")
	}
	if err := s.store.SetAPIKeyUsedTimestamp(user.ID, key); err != nil {
		return err
	}
	return s.createSession(w, r, user)
}

func (s *server) createSession(w http.ResponseWriter, r *http.Request, user *model.User) error {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	token := "fs_" + base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(token))
	if err := s.store.CreateFoloSession(r.Context(), user.ID, hash[:], time.Now().Add(sessionLifetime)); err != nil {
		return err
	}
	s.cookie(w, r, token, int(sessionLifetime.Seconds()))
	return wire(w, obj{"redirect": false, "user": publicUser(user)})
}
func (s *server) signOut(w http.ResponseWriter, r *http.Request) error {
	session, err := s.session(r)
	if err != nil {
		return err
	}
	if session != nil {
		if err := s.store.DeleteFoloSession(r.Context(), session.ID); err != nil {
			return err
		}
	}
	s.cookie(w, r, "", -1)
	return wire(w, obj{"success": true})
}
