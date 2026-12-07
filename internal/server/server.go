package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apihub/internal/mail"
	"apihub/internal/store"
	"golang.org/x/crypto/bcrypt"
)

//go:embed web
var webFS embed.FS

const Version = "1.0.0"

type Server struct {
	db       *store.DB
	client   *http.Client
	tpl      map[string]*template.Template
	logger   *log.Logger
	started  time.Time
	static   fs.FS
	loginMu  sync.Mutex
	attempts map[string]*loginAttempts

	lastReq      atomic.Int64 // unix seconds of the previous relay request
	inflight     atomic.Int64 // relay requests currently being processed
	alertMu      sync.Mutex
	quotaAlertAt map[int64]int64 // channel id -> last alert unix time
}

type loginAttempts struct {
	count int
	until time.Time
}

func New(db *store.DB, logger *log.Logger) (*Server, error) {
	s := &Server{
		db:           db,
		logger:       logger,
		started:      time.Now(),
		attempts:     map[string]*loginAttempts{},
		quotaAlertAt: map[int64]int64{},
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		// No ResponseHeaderTimeout: each request carries its own deadline from
		// the request/stream timeout settings, so long first tokens are allowed.
	}
	s.client = &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return fmt.Errorf("too many redirects")
			}
			// Never leak the upstream key to another host.
			if req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
	staticFS, err := fs.Sub(webFS, "web/static")
	if err != nil {
		return nil, err
	}
	s.static = staticFS

	funcs := template.FuncMap{
		"version": func() string { return Version },
		"asset": func(name string) string {
			b, err := fs.ReadFile(s.static, name)
			if err != nil {
				return name
			}
			sum := sha256.Sum256(b)
			return name + "?v=" + hex.EncodeToString(sum[:4])
		},
	}
	pages := map[string]string{
		"dashboard": "dashboard.html",
		"channels":  "channels.html",
		"channel":   "channel.html",
		"keys":      "keys.html",
		"logs":      "logs.html",
		"settings":  "settings.html",
	}
	s.tpl = map[string]*template.Template{}
	for name, file := range pages {
		t, err := template.New("layout.html").Funcs(funcs).ParseFS(webFS,
			"web/templates/layout.html", "web/templates/"+file)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", file, err)
		}
		s.tpl[name] = t
	}
	for _, name := range []string{"login", "setup"} {
		t, err := template.New(name+".html").Funcs(funcs).ParseFS(webFS, "web/templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		s.tpl[name] = t
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.Handle("GET /static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		http.FileServer(http.FS(s.static)).ServeHTTP(w, r)
	})))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.Ping(); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	// HTML pages
	mux.HandleFunc("GET /login", s.pageLogin)
	mux.HandleFunc("GET /setup", s.pageSetup)
	mux.HandleFunc("GET /{$}", s.authed(s.page("dashboard")))
	mux.HandleFunc("GET /channels", s.authed(s.page("channels")))
	mux.HandleFunc("GET /keys", s.authed(s.page("keys")))
	mux.HandleFunc("GET /channels/{id}", s.authed(s.page("channel")))
	mux.HandleFunc("GET /logs", s.authed(s.page("logs")))
	mux.HandleFunc("GET /settings", s.authed(s.page("settings")))

	// Auth
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("POST /api/setup", s.handleSetup)
	mux.HandleFunc("GET /api/me", s.handleMe)

	// Admin API
	mux.HandleFunc("GET /api/overview", s.authedAPI(s.apiOverview))
	mux.HandleFunc("GET /api/channels", s.authedAPI(s.apiChannels))
	mux.HandleFunc("POST /api/channels", s.authedAPI(s.apiChannelCreate))
	mux.HandleFunc("GET /api/channels/{id}", s.authedAPI(s.apiChannelDetail))
	mux.HandleFunc("PUT /api/channels/{id}", s.authedAPI(s.apiChannelUpdate))
	mux.HandleFunc("DELETE /api/channels/{id}", s.authedAPI(s.apiChannelDelete))
	mux.HandleFunc("POST /api/channels/apply", s.authedAPI(s.apiChannelsApply))
	mux.HandleFunc("POST /api/channels/{id}/recover", s.authedAPI(s.apiChannelRecover))
	mux.HandleFunc("POST /api/channels/{id}/disable", s.authedAPI(s.apiChannelDisable))
	mux.HandleFunc("POST /api/channels/{id}/test", s.authedAPI(s.apiChannelTest))
	mux.HandleFunc("POST /api/channels/{id}/move", s.authedAPI(s.apiChannelMove))
	mux.HandleFunc("GET /api/logs", s.authedAPI(s.apiLogs))
	mux.HandleFunc("GET /api/logs.csv", s.authedAPI(s.apiLogsCSV))
	mux.HandleFunc("GET /api/meta", s.authedAPI(s.apiMeta))
	mux.HandleFunc("GET /api/settings", s.authedAPI(s.apiGetSettings))
	mux.HandleFunc("PUT /api/settings", s.authedAPI(s.apiPutSettings))
	mux.HandleFunc("POST /api/settings/test-mail", s.authedAPI(s.apiTestMail))
	mux.HandleFunc("GET /api/keys", s.authedAPI(s.apiKeys))
	mux.HandleFunc("POST /api/keys", s.authedAPI(s.apiKeyCreate))
	mux.HandleFunc("DELETE /api/keys/{id}", s.authedAPI(s.apiKeyDelete))
	mux.HandleFunc("POST /api/keys/{id}/toggle", s.authedAPI(s.apiKeyToggle))
	mux.HandleFunc("GET /api/admin-tokens", s.authedAPI(s.apiAdminTokens))
	mux.HandleFunc("POST /api/admin-tokens", s.authedAPI(s.apiAdminTokenCreate))
	mux.HandleFunc("DELETE /api/admin-tokens/{id}", s.authedAPI(s.apiAdminTokenDelete))
	mux.HandleFunc("POST /api/admin-tokens/{id}/toggle", s.authedAPI(s.apiAdminTokenToggle))
	mux.HandleFunc("PUT /api/password", s.authedAPI(s.apiChangePassword))

	// Relay
	mux.HandleFunc("/v1/", s.relayHandler)

	return s.common(mux)
}

func (s *Server) common(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Printf("panic: %v", rec)
				openAIError(w, http.StatusInternalServerError, "server_error", "internal error")
			}
		}()
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; script-src 'self'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}

// ---------- auth ----------

func (s *Server) authed(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.db.GetSetting("admin_password_hash", "") == "" {
			http.Redirect(w, r, "/setup", http.StatusSeeOther)
			return
		}
		if !s.sessionOK(r) {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		h(w, r)
	}
}

func (s *Server) authedAPI(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.db.GetSetting("admin_password_hash", "") == "" {
			writeJSON(w, http.StatusPreconditionRequired, map[string]any{"error": "setup required"})
			return
		}
		// A management token (Authorization: Bearer / X-Apihub-Token) grants the
		// same access as a logged-in admin, for scripts and integrations. It is
		// not a browser cookie, so CSRF/origin checks do not apply.
		if tok, provided := s.tokenAuth(r); provided {
			if tok == nil {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid admin token"})
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if ct := r.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "application/json") {
					writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "expected application/json"})
					return
				}
			}
			h(w, r)
			return
		}
		if !s.sessionOK(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Header.Get("X-Apihub-CSRF") != "1" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "missing csrf header"})
				return
			}
			if origin := r.Header.Get("Origin"); origin != "" {
				if !sameOrigin(origin, r.Host) {
					writeJSON(w, http.StatusForbidden, map[string]any{"error": "bad origin"})
					return
				}
			}
			if ct := r.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "application/json") {
				writeJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "expected application/json"})
				return
			}
		}
		h(w, r)
	}
}

// tokenAuth reads a management token from the request. The bool reports whether
// any token was supplied; a nil token with true means the token was rejected.
func (s *Server) tokenAuth(r *http.Request) (*store.AdminToken, bool) {
	var tok string
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		tok = strings.TrimSpace(h[7:])
	}
	if tok == "" {
		tok = strings.TrimSpace(r.Header.Get("X-Apihub-Token"))
	}
	if tok == "" {
		return nil, false
	}
	t, err := s.db.FindAdminToken(tok)
	if err != nil {
		return nil, true
	}
	s.db.TouchAdminToken(t.ID)
	return t, true
}

func sameOrigin(origin, host string) bool {
	origin = strings.TrimSuffix(origin, "/")
	origin = strings.TrimPrefix(origin, "https://")
	origin = strings.TrimPrefix(origin, "http://")
	return strings.EqualFold(origin, host)
}

func (s *Server) secret() []byte {
	sec := s.db.GetSetting("session_secret", "")
	if sec == "" {
		sec = randomHex(32)
		_ = s.db.SetSetting("session_secret", sec)
	}
	raw, _ := hex.DecodeString(sec)
	return raw
}

func (s *Server) newSessionValue() string {
	payload := fmt.Sprintf("%d:%s", time.Now().Add(7*24*time.Hour).Unix(), randomHex(8))
	mac := hmac.New(sha256.New, s.secret())
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) sessionOK(r *http.Request) bool {
	c, err := r.Cookie("apihub_session")
	if err != nil || c.Value == "" {
		return false
	}
	parts := strings.SplitN(c.Value, ".", 2)
	if len(parts) != 2 {
		return false
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.secret())
	mac.Write(payloadBytes)
	want := mac.Sum(nil)
	got, err := hex.DecodeString(parts[1])
	if err != nil || subtle.ConstantTimeCompare(want, got) != 1 {
		return false
	}
	payload := string(payloadBytes)
	idx := strings.Index(payload, ":")
	if idx < 0 {
		return false
	}
	exp, err := strconv.ParseInt(payload[:idx], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	return true
}

func (s *Server) setSession(w http.ResponseWriter, r *http.Request) {
	secure := r.TLS != nil || strings.EqualFold(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     "apihub_session",
		Value:    s.newSessionValue(),
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   7 * 24 * 3600,
	})
}

func (s *Server) clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: "apihub_session", Value: "", Path: "/", HttpOnly: true, MaxAge: -1})
}

func (s *Server) checkPassword(pw string) bool {
	hash := s.db.GetSetting("admin_password_hash", "")
	if hash == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

func (s *Server) rateLimited(ip string) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	now := time.Now()
	a := s.attempts[ip]
	if a == nil || now.After(a.until) {
		s.attempts[ip] = &loginAttempts{count: 1, until: now.Add(10 * time.Minute)}
		return false
	}
	a.count++
	return a.count > 12
}

// ---------- page handlers ----------

type pageData struct {
	Title     string
	Active    string
	SiteName  string
	Version   string
	ChannelID string
}

func (s *Server) page(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, ok := s.tpl[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		data := pageData{
			SiteName: s.db.GetSetting("site_name", "API 聚合台"),
			Version:  Version,
			Active:   name,
		}
		switch name {
		case "dashboard":
			data.Title = "概览"
		case "channels":
			data.Title = "渠道"
		case "channel":
			data.Title = "渠道详情"
			data.ChannelID = r.PathValue("id")
		case "logs":
			data.Title = "使用日志"
		case "settings":
			data.Title = "设置"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := t.ExecuteTemplate(w, "layout", data); err != nil {
			s.logger.Printf("render %s: %v", name, err)
		}
	}
}

func (s *Server) pageLogin(w http.ResponseWriter, r *http.Request) {
	if s.db.GetSetting("admin_password_hash", "") == "" {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if s.sessionOK(r) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tpl["login"].ExecuteTemplate(w, "login.html", map[string]any{"Version": Version})
}

func (s *Server) pageSetup(w http.ResponseWriter, r *http.Request) {
	if s.db.GetSetting("admin_password_hash", "") != "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = s.tpl["setup"].ExecuteTemplate(w, "setup.html", map[string]any{"Version": Version})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIPOf(r)
	if s.rateLimited(ip) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "尝试过于频繁，请 10 分钟后再试"})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if !s.checkPassword(req.Password) {
		time.Sleep(300 * time.Millisecond)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "密码错误"})
		return
	}
	s.setSession(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.clearSession(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if s.db.GetSetting("admin_password_hash", "") != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "已初始化"})
		return
	}
	var req struct {
		Password string `json:"password"`
		SiteName string `json:"site_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if len(req.Password) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "管理员密码至少 8 位"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "hash failed"})
		return
	}
	_ = s.db.SetSetting("admin_password_hash", string(hash))
	_ = s.db.SetSetting("session_secret", randomHex(32))
	if strings.TrimSpace(req.SiteName) != "" {
		_ = s.db.SetSetting("site_name", strings.TrimSpace(req.SiteName))
	}
	key := "sk-apihub-" + randomHex(24)
	if _, err := s.db.CreateAPIKey("默认密钥", key); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	s.setSession(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "api_key": key})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": s.sessionOK(r),
		"initialized":   s.db.GetSetting("admin_password_hash", "") != "",
		"site_name":     s.db.GetSetting("site_name", "API 聚合台"),
		"version":       Version,
	})
}

func (s *Server) apiChangePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Old string `json:"old_password"`
		New string `json:"new_password"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if !s.checkPassword(req.Old) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "原密码错误"})
		return
	}
	if len(req.New) < 8 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "新密码至少 8 位"})
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(req.New), bcrypt.DefaultCost)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	_ = s.db.SetSetting("admin_password_hash", string(hash))
	_ = s.db.SetSetting("session_secret", randomHex(32))
	s.setSession(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// pickChannels returns the call order for the current mode. Manual mode uses
// exactly one operator-selected channel and never fails over.
func (s *Server) pickChannels(manual bool) ([]*store.Channel, error) {
	if manual {
		id := int64(s.db.GetSettingInt("manual_channel_id", 0))
		if id <= 0 {
			return nil, nil
		}
		ch, err := s.db.GetChannel(id)
		if err != nil {
			return nil, nil
		}
		return []*store.Channel{ch}, nil
	}
	return s.db.RoutableChannels()
}

func (s *Server) smtpConfig() mail.Config {
	to := []string{}
	for _, p := range strings.FieldsFunc(s.db.GetSetting("smtp_to", ""), func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n'
	}) {
		if p = strings.TrimSpace(p); p != "" {
			to = append(to, p)
		}
	}
	return mail.Config{
		Host:     strings.TrimSpace(s.db.GetSetting("smtp_host", "")),
		Port:     s.db.GetSettingInt("smtp_port", 587),
		Username: s.db.GetSetting("smtp_username", ""),
		Password: s.db.GetSetting("smtp_password", ""),
		From:     strings.TrimSpace(s.db.GetSetting("smtp_from", "")),
		To:       to,
		TLS:      s.db.GetSetting("smtp_tls", "0") == "1",
	}
}

// alertQuota e-mails the operator when a channel runs out of balance. Alerts
// are deduplicated per channel so a burst of requests sends one mail.
func (s *Server) alertQuota(ch *store.Channel, status int, reason string) {
	if s.db.GetSetting("alert_enabled", "1") != "1" {
		return
	}
	cfg := s.smtpConfig()
	if !cfg.Valid() {
		return
	}
	cooldown := int64(s.db.GetSettingInt("alert_cooldown_seconds", 3600))
	now := time.Now().Unix()
	s.alertMu.Lock()
	if last, ok := s.quotaAlertAt[ch.ID]; ok && now-last < cooldown {
		s.alertMu.Unlock()
		return
	}
	s.quotaAlertAt[ch.ID] = now
	s.alertMu.Unlock()

	site := s.db.GetSetting("site_name", "API 聚合台")
	subject := fmt.Sprintf("【%s】渠道余额不足：%s", site, ch.Name)
	body := fmt.Sprintf("时间：%s\n站点：%s\n渠道：%s（ID %d）\n上游模型：%s\nHTTP 状态：%d\n错误：%s\n\n该渠道已转入“需手动恢复”，充值或更换 Key 后在控制台点击「恢复」即可重新参与调用。\n",
		time.Now().Format("2006-01-02 15:04:05"), site, ch.Name, ch.ID, ch.EffectiveModel(), status, reason)
	go func() {
		if err := mail.Send(cfg, subject, body); err != nil {
			s.logf("quota alert mail failed: %v", err)
			return
		}
		s.logf("quota alert mail sent for channel %d", ch.ID)
	}()
}

func (s *Server) logf(format string, args ...any) {
	s.logger.Printf(format, args...)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
