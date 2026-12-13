package main

// HTTP 层：路由、鉴权、SSE 实时流、静态页面。
// 令牌体系与应用一样分三级：管理令牌、客户端令牌（只读）、应用令牌（只推）。

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

type Server struct {
	st          *Store
	adminToken  string
	retention   int
	push        *Pusher
	mu          sync.Mutex
	streams     map[int]chan messageOut
	streamSeq   int
	startedAt   time.Time
}

type messageOut struct {
	ID        int64          `json:"id"`
	AppID     int64          `json:"app_id"`
	AppName   string         `json:"app_name"`
	Title     string         `json:"title"`
	Message   string         `json:"message"`
	Priority  int            `json:"priority"`
	Extras    map[string]any `json:"extras"`
	CreatedAt string         `json:"created_at"`
	TS        int64          `json:"ts"`
}

func toOut(m Message) messageOut {
	return messageOut{
		ID:        m.ID,
		AppID:     m.AppID,
		AppName:   m.AppName,
		Title:     m.Title,
		Message:   m.Message,
		Priority:  m.Priority,
		Extras:    m.Extras,
		CreatedAt: time.Unix(m.CreatedAt, 0).Format(time.RFC3339),
		TS:        m.CreatedAt,
	}
}

func NewServer(st *Store, adminToken string, retention int, push *Pusher) *Server {
	return &Server{
		st:         st,
		adminToken: adminToken,
		retention:  retention,
		push:       push,
		streams:    map[int]chan messageOut{},
		startedAt:  time.Now(),
	}
}

func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /message", s.handlePushMessage)
	mux.HandleFunc("GET /api/messages", s.handleListMessages)
	mux.HandleFunc("DELETE /api/messages", s.handleClearMessages)
	mux.HandleFunc("DELETE /api/messages/{id}", s.handleDeleteMessage)
	mux.HandleFunc("GET /api/stream", s.handleStream)
	mux.HandleFunc("GET /api/apps", s.handleListApps)
	mux.HandleFunc("POST /api/apps", s.handleCreateApp)
	mux.HandleFunc("DELETE /api/apps/{id}", s.handleDeleteApp)
	mux.HandleFunc("GET /api/clients", s.handleListClients)
	mux.HandleFunc("POST /api/clients", s.handleCreateClient)
	mux.HandleFunc("DELETE /api/clients/{id}", s.handleDeleteClient)
	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/push/key", s.handlePushKey)
	mux.HandleFunc("POST /api/push/subscribe", s.handleSubscribe)
	mux.HandleFunc("POST /api/push/test", s.handlePushTest)
	mux.HandleFunc("GET /manifest.webmanifest", s.handleManifest)
	mux.HandleFunc("GET /sw.js", s.handleServiceWorker)
	mux.HandleFunc("GET /icon.svg", s.handleIcon)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	return logRequests(mux)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		if r.URL.Path != "/api/stream" {
			fmt.Printf("%s %s %d %s\n", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Flush 让 SSE 能透过包装器工作
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ---------------- 鉴权 ----------------

func tokenFrom(r *http.Request) string {
	if v := r.Header.Get("X-Gotify-Key"); v != "" {
		return strings.TrimSpace(v)
	}
	if v := r.Header.Get("X-Notifyd-Key"); v != "" {
		return strings.TrimSpace(v)
	}
	if v := r.Header.Get("Authorization"); len(v) > 7 && strings.EqualFold(v[:7], "bearer ") {
		return strings.TrimSpace(v[7:])
	}
	return strings.TrimSpace(r.URL.Query().Get("token"))
}

func sameToken(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// role 返回 admin / client / ""
func (s *Server) role(token string) string {
	if token == "" {
		return ""
	}
	if sameToken(token, s.adminToken) {
		return "admin"
	}
	if _, ok := s.st.ClientByToken(token); ok {
		return "client"
	}
	return ""
}

func (s *Server) auth(w http.ResponseWriter, r *http.Request, needAdmin bool) bool {
	role := s.role(tokenFrom(r))
	if role == "" {
		writeErr(w, http.StatusUnauthorized, "令牌无效")
		return false
	}
	if needAdmin && role != "admin" {
		writeErr(w, http.StatusForbidden, "需要管理令牌")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"detail": msg})
}

// ---------------- 推送入口 ----------------

func (s *Server) handlePushMessage(w http.ResponseWriter, r *http.Request) {
	token := tokenFrom(r)
	app, ok := s.st.AppByToken(token)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "应用令牌无效")
		return
	}

	if err := r.ParseForm(); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体解析失败")
		return
	}

	var title, body string
	var priority int
	extras := map[string]any{}

	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "读取请求体失败")
			return
		}
		var payload map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &payload); err != nil {
				writeErr(w, http.StatusBadRequest, "JSON 解析失败")
				return
			}
		}
		title = str(payload["title"])
		body = str(payload["message"])
		if body == "" {
			body = str(payload["body"])
		}
		priority = toPriority(payload["priority"])
		if e, ok := payload["extras"].(map[string]any); ok {
			extras = e
		}
	} else {
		title = r.FormValue("title")
		body = r.FormValue("message")
		if body == "" {
			body = r.FormValue("body")
		}
		if v := r.FormValue("priority"); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				priority = clampPriority(n)
			}
		}
	}

	// URL 参数兜底，方便一行 curl
	if title == "" {
		title = r.URL.Query().Get("title")
	}
	if body == "" {
		body = r.URL.Query().Get("message")
	}
	if title == "" && strings.TrimSpace(body) == "" {
		writeErr(w, http.StatusBadRequest, "title 与 message 不能同时为空")
		return
	}

	msg := s.st.AddMessage(app.ID, title, body, priority, extras)
	s.broadcast(*msg)
	if s.push != nil {
		go s.push.Send(*msg)
	}
	writeJSON(w, http.StatusOK, map[string]int64{"id": msg.ID})
}

func str(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func toPriority(v any) int {
	switch t := v.(type) {
	case float64:
		return clampPriority(int(t))
	case string:
		if n, err := strconv.Atoi(t); err == nil {
			return clampPriority(n)
		}
	}
	return 0
}

func clampPriority(p int) int {
	if p < 0 {
		return 0
	}
	if p > 10 {
		return 10
	}
	return p
}

// ---------------- 消息读写 ----------------

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, false) {
		return
	}
	q := r.URL.Query()
	f := MessageFilter{
		Limit:       atoiDefault(q.Get("limit"), 100),
		AppID:       int64(atoiDefault(q.Get("app_id"), 0)),
		BeforeID:    int64(atoiDefault(q.Get("before_id"), 0)),
		AfterID:     int64(atoiDefault(q.Get("after_id"), 0)),
		MinPriority: atoiDefault(q.Get("min_priority"), 0),
		Query:       q.Get("q"),
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	msgs, total := s.st.Messages(f)
	out := make([]messageOut, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, toOut(m))
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": out, "total": total})
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func (s *Server) handleDeleteMessage(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, false) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "ID 不合法")
		return
	}
	s.st.DeleteMessage(id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleClearMessages(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	s.st.ClearMessages()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------------- SSE ----------------

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, false) {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "不支持流式响应")
		return
	}
	ch := make(chan messageOut, 64)
	s.mu.Lock()
	s.streamSeq++
	id := s.streamSeq
	s.streams[id] = ch
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.streams, id)
		s.mu.Unlock()
		close(ch)
	}()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "retry: 3000\n\n")
	flusher.Flush()

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case m := <-ch:
			b, err := json.Marshal(m)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		case <-ticker.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func (s *Server) broadcast(m Message) {
	out := toOut(m)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ch := range s.streams {
		select {
		case ch <- out:
		default: // 前端卡住就丢，宁可丢也不能堵住推送
		}
	}
}

// ---------------- 应用 / 令牌 ----------------

func (s *Server) handleListApps(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	counts := s.st.AppCounts()
	apps := s.st.Apps()
	out := make([]map[string]any, 0, len(apps))
	for _, a := range apps {
		out = append(out, map[string]any{
			"id": a.ID, "name": a.Name, "token": a.Token, "count": counts[a.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": out})
}

func (s *Server) handleCreateApp(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	var body struct{ Name string `json:"name"` }
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "缺少应用名")
		return
	}
	app, err := s.st.CreateApp(name)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": app.Name, "token": app.Token})
}

func (s *Server) handleDeleteApp(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "ID 不合法")
		return
	}
	s.st.DeleteApp(id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleListClients(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clients": s.st.Clients()})
}

func (s *Server) handleCreateClient(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	var body struct{ Name string `json:"name"` }
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "新客户端"
	}
	c := s.st.CreateClient(name)
	writeJSON(w, http.StatusOK, map[string]string{"name": c.Name, "token": c.Token})
}

func (s *Server) handleDeleteClient(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "ID 不合法")
		return
	}
	s.st.DeleteClient(id)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------------- 杂项 ----------------

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	role := s.role(tokenFrom(r))
	if role == "" {
		writeErr(w, http.StatusUnauthorized, "令牌无效")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"role":           role,
		"push":           s.push != nil,
		"retention_days": s.retention,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"messages": s.st.MessageCount(),
		"uptime":   int(time.Since(s.startedAt).Seconds()),
		"ts":       time.Now().Unix(),
	})
}

// ---------------- 静态资源 ----------------

func (s *Server) serveEmbedded(w http.ResponseWriter, name, ctype string) {
	b, err := webFS.ReadFile("web/" + name)
	if err != nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", ctype)
	if name == "index.html" {
		w.Header().Set("Cache-Control", "no-store")
	}
	_, _ = w.Write(b)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.serveEmbedded(w, "index.html", "text/html; charset=utf-8")
}

func (s *Server) handleServiceWorker(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Service-Worker-Allowed", "/")
	w.Header().Set("Cache-Control", "no-cache")
	s.serveEmbedded(w, "sw.js", "application/javascript; charset=utf-8")
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	m := map[string]any{
		"name":             "通知中心",
		"short_name":       "通知",
		"start_url":        "/",
		"scope":            "/",
		"display":          "standalone",
		"background_color": "#0d1117",
		"theme_color":      "#0d1117",
		"icons": []map[string]string{
			{"src": "/icon.svg", "sizes": "any", "type": "image/svg+xml", "purpose": "any maskable"},
		},
	}
	w.Header().Set("Content-Type", "application/manifest+json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(m)
}

func (s *Server) handleIcon(w http.ResponseWriter, r *http.Request) {
	svg := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 192 192">` +
		`<rect width="192" height="192" rx="40" fill="#0d1117"/>` +
		`<path d="M96 36a40 40 0 0 0-40 40v26l-12 20h104l-12-20V76a40 40 0 0 0-40-40z" ` +
		`fill="none" stroke="#58a6ff" stroke-width="9" stroke-linejoin="round"/>` +
		`<path d="M80 138a16 16 0 0 0 32 0" fill="none" stroke="#58a6ff" stroke-width="9" stroke-linecap="round"/></svg>`
	w.Header().Set("Content-Type", "image/svg+xml")
	_, _ = io.WriteString(w, svg)
}

// ---------------- 推送订阅接口 ----------------

func (s *Server) handlePushKey(w http.ResponseWriter, r *http.Request) {
	if s.push == nil {
		writeJSON(w, http.StatusOK, map[string]any{"key": "", "enabled": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": s.push.PublicKey, "enabled": true})
}

func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, false) {
		return
	}
	var body struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "订阅内容解析失败")
		return
	}
	if body.Endpoint == "" || body.Keys.P256dh == "" || body.Keys.Auth == "" {
		writeErr(w, http.StatusBadRequest, "缺少 endpoint 或密钥")
		return
	}
	s.st.Subscribe(body.Endpoint, body.Keys.P256dh, body.Keys.Auth)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handlePushTest(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r, true) {
		return
	}
	msg := s.st.AddMessage(0, "测试通知", "看到这条说明推送链路通了。", 5, map[string]any{})
	s.broadcast(*msg)
	if s.push != nil {
		go s.push.Send(*msg)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "push_enabled": s.push != nil})
}