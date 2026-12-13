package main

// 存储层：只用一个追加写的日志文件，不依赖任何数据库驱动。
// 每行一条记录，进程重启后按顺序回放；记录数膨胀到阈值时自动压实成一份快照。

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type App struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Token     string `json:"token"`
	CreatedAt int64  `json:"created_at"`
}

type Client struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Token     string `json:"token"`
	CreatedAt int64  `json:"created_at"`
}

type Message struct {
	ID        int64          `json:"id"`
	AppID     int64          `json:"app_id"`
	AppName   string         `json:"app_name,omitempty"`
	Title     string         `json:"title"`
	Message   string         `json:"message"`
	Priority  int            `json:"priority"`
	Extras    map[string]any `json:"extras"`
	CreatedAt int64          `json:"created_at"`
}

type Subscription struct {
	ID        int64  `json:"id"`
	Endpoint  string `json:"endpoint"`
	P256dh    string `json:"p256dh"`
	Auth      string `json:"auth"`
	CreatedAt int64  `json:"created_at"`
}

type journalRec struct {
	T      string        `json:"t"`
	App    *App          `json:"app,omitempty"`
	Client *Client       `json:"client,omitempty"`
	Msg    *Message      `json:"msg,omitempty"`
	Sub    *Subscription `json:"sub,omitempty"`
	ID     int64         `json:"id,omitempty"`
}

type Store struct {
	mu       sync.RWMutex
	path     string
	f        *os.File
	lines    int
	maxMsgs  int
	apps     map[int64]*App
	clients  map[int64]*Client
	msgs     []*Message // 按 ID 升序
	subs     []*Subscription
	nextApp  int64
	nextCli  int64
	nextMsg  int64
	nextSub  int64
}

func randomToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func OpenStore(dir string, maxMsgs int) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{
		path:    filepath.Join(dir, "journal.ndjson"),
		maxMsgs: maxMsgs,
		apps:    map[int64]*App{},
		clients: map[int64]*Client{},
	}
	if err := s.replay(); err != nil {
		return nil, err
	}
	if s.nextApp == 0 {
		s.nextApp = 1
	}
	if s.nextCli == 0 {
		s.nextCli = 1
	}
	if s.nextMsg == 0 {
		s.nextMsg = 1
	}
	if s.nextSub == 0 {
		s.nextSub = 1
	}
	// 首次启动给一套默认的应用和只读令牌，省得用户先点半天
	if len(s.apps) == 0 {
		s.CreateApp("默认应用")
	}
	if len(s.clients) == 0 {
		s.CreateClient("默认网页客户端")
	}
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	s.f = f
	// 空白记录太多就压实
	if s.lines > 3*(len(s.msgs)+len(s.apps)+len(s.clients)+len(s.subs))+100 {
		if err := s.Compact(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) replay() error {
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		s.lines++
		var r journalRec
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			continue // 坏行直接跳过，不影响整体
		}
		s.apply(&r)
	}
	return sc.Err()
}

// apply 只改内存状态，调用方负责加锁（启动阶段没有并发，可直接调）
func (s *Store) apply(r *journalRec) {
	switch r.T {
	case "app":
		if r.App != nil {
			a := *r.App
			s.apps[a.ID] = &a
			if a.ID >= s.nextApp {
				s.nextApp = a.ID + 1
			}
		}
	case "app_del":
		delete(s.apps, r.ID)
	case "client":
		if r.Client != nil {
			c := *r.Client
			s.clients[c.ID] = &c
			if c.ID >= s.nextCli {
				s.nextCli = c.ID + 1
			}
		}
	case "client_del":
		delete(s.clients, r.ID)
	case "msg":
		if r.Msg != nil {
			m := *r.Msg
			if m.Extras == nil {
				m.Extras = map[string]any{}
			}
			s.msgs = append(s.msgs, &m)
			if m.ID >= s.nextMsg {
				s.nextMsg = m.ID + 1
			}
		}
	case "msg_del":
		for i, m := range s.msgs {
			if m.ID == r.ID {
				s.msgs = append(s.msgs[:i], s.msgs[i+1:]...)
				break
			}
		}
	case "msg_clear":
		s.msgs = nil
	case "sub":
		if r.Sub != nil {
			sub := *r.Sub
			s.subs = append(s.subs, &sub)
			if sub.ID >= s.nextSub {
				s.nextSub = sub.ID + 1
			}
		}
	case "sub_del":
		for i, sub := range s.subs {
			if sub.ID == r.ID {
				s.subs = append(s.subs[:i], s.subs[i+1:]...)
				break
			}
		}
	}
}

func (s *Store) append(r *journalRec) {
	if s.f == nil {
		return
	}
	b, err := json.Marshal(r)
	if err != nil {
		return
	}
	b = append(b, '\n')
	if _, err := s.f.Write(b); err != nil {
		fmt.Fprintf(os.Stderr, "[notifyd] 写日志失败: %v\n", err)
		return
	}
	_ = s.f.Sync()
	s.lines++
}

// Compact 把当前状态重写成干净的快照
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.compactLocked()
}

func (s *Store) compactLocked() error {
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := func(r journalRec) {
		b, err := json.Marshal(r)
		if err != nil {
			return
		}
		w.Write(b)
		w.WriteByte('\n')
	}
	for _, a := range s.apps {
		enc(journalRec{T: "app", App: a})
	}
	for _, c := range s.clients {
		enc(journalRec{T: "client", Client: c})
	}
	for _, sub := range s.subs {
		enc(journalRec{T: "sub", Sub: sub})
	}
	for _, m := range s.msgs {
		enc(journalRec{T: "msg", Msg: m})
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	f.Close()

	old := s.f
	s.f = nil
	if err := os.Rename(tmp, s.path); err != nil {
		s.f = old
		return err
	}
	if old != nil {
		old.Close()
	}
	nf, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	s.f = nf
	s.lines = len(s.apps) + len(s.clients) + len(s.subs) + len(s.msgs)
	return nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f != nil {
		return s.f.Close()
	}
	return nil
}

// ---------------- 应用 ----------------

func (s *Store) CreateApp(name string) (*App, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.apps {
		if a.Name == name {
			return nil, fmt.Errorf("应用名已存在")
		}
	}
	a := &App{ID: s.nextApp, Name: name, Token: randomToken(), CreatedAt: time.Now().Unix()}
	s.nextApp++
	s.apps[a.ID] = a
	s.append(&journalRec{T: "app", App: a})
	return a, nil
}

func (s *Store) DeleteApp(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.apps, id)
	s.append(&journalRec{T: "app_del", ID: id})
	kept := s.msgs[:0]
	for _, m := range s.msgs {
		if m.AppID != id {
			kept = append(kept, m)
		}
	}
	s.msgs = kept
}

func (s *Store) Apps() []App {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]App, 0, len(s.apps))
	for _, a := range s.apps {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *Store) AppByToken(token string) (*App, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, a := range s.apps {
		if a.Token == token {
			cp := *a
			return &cp, true
		}
	}
	return nil, false
}

func (s *Store) AppCounts() map[int64]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := map[int64]int{}
	for _, m := range s.msgs {
		out[m.AppID]++
	}
	return out
}

// ---------------- 客户端令牌 ----------------

func (s *Store) CreateClient(name string) *Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := &Client{ID: s.nextCli, Name: name, Token: randomToken(), CreatedAt: time.Now().Unix()}
	s.nextCli++
	s.clients[c.ID] = c
	s.append(&journalRec{T: "client", Client: c})
	return c
}

func (s *Store) DeleteClient(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.clients, id)
	s.append(&journalRec{T: "client_del", ID: id})
}

func (s *Store) Clients() []Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Client, 0, len(s.clients))
	for _, c := range s.clients {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *Store) ClientByToken(token string) (*Client, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.clients {
		if c.Token == token {
			cp := *c
			return &cp, true
		}
	}
	return nil, false
}

// ---------------- 消息 ----------------

func (s *Store) AddMessage(appID int64, title, body string, priority int, extras map[string]any) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := &Message{
		ID:        s.nextMsg,
		AppID:     appID,
		Title:     title,
		Message:   body,
		Priority:  priority,
		Extras:    extras,
		CreatedAt: time.Now().Unix(),
	}
	if m.Extras == nil {
		m.Extras = map[string]any{}
	}
	if a, ok := s.apps[appID]; ok {
		m.AppName = a.Name
	}
	s.nextMsg++
	s.msgs = append(s.msgs, m)
	s.append(&journalRec{T: "msg", Msg: m})

	// 超过上限就丢最旧的
	over := len(s.msgs) - s.maxMsgs
	if over > 0 {
		s.msgs = append([]*Message(nil), s.msgs[over:]...)
		go func() { _ = s.Compact() }()
	}
	cp := *m
	return &cp
}

func (s *Store) DeleteMessage(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.msgs {
		if m.ID == id {
			s.msgs = append(s.msgs[:i], s.msgs[i+1:]...)
			break
		}
	}
	s.append(&journalRec{T: "msg_del", ID: id})
}

func (s *Store) ClearMessages() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = nil
	s.append(&journalRec{T: "msg_clear"})
}

type MessageFilter struct {
	Limit       int
	AppID       int64
	BeforeID    int64
	AfterID     int64
	MinPriority int
	Query       string
}

func (s *Store) Messages(f MessageFilter) ([]Message, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := len(s.msgs)
	q := strings.ToLower(f.Query)
	out := make([]Message, 0, 64)
	for i := len(s.msgs) - 1; i >= 0; i-- { // 新的在前
		m := s.msgs[i]
		if f.AppID > 0 && m.AppID != f.AppID {
			continue
		}
		if f.BeforeID > 0 && m.ID >= f.BeforeID {
			continue
		}
		if f.AfterID > 0 && m.ID <= f.AfterID {
			continue
		}
		if f.MinPriority > 0 && m.Priority < f.MinPriority {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(m.Title), q) &&
			!strings.Contains(strings.ToLower(m.Message), q) {
			continue
		}
		out = append(out, *m)
		if f.Limit > 0 && len(out) >= f.Limit {
			break
		}
	}
	return out, total
}

func (s *Store) MessageCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.msgs)
}

// Prune 清理超过保留天数的消息；返回删除条数
func (s *Store) Prune(days int) int {
	if days <= 0 {
		return 0
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	s.mu.Lock()
	kept := s.msgs[:0]
	removed := 0
	for _, m := range s.msgs {
		if m.CreatedAt < cutoff {
			removed++
			continue
		}
		kept = append(kept, m)
	}
	s.msgs = kept
	s.mu.Unlock()
	if removed > 0 {
		_ = s.Compact()
	}
	return removed
}

// ---------------- 推送订阅 ----------------

func (s *Store) Subscribe(endpoint, p256dh, auth string) {
	if endpoint == "" || p256dh == "" || auth == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sub := range s.subs {
		if sub.Endpoint == endpoint {
			return // 已存在，幂等
		}
	}
	sub := &Subscription{ID: s.nextSub, Endpoint: endpoint, P256dh: p256dh, Auth: auth, CreatedAt: time.Now().Unix()}
	s.nextSub++
	s.subs = append(s.subs, sub)
	s.append(&journalRec{T: "sub", Sub: sub})
}

func (s *Store) Subscriptions() []Subscription {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Subscription, 0, len(s.subs))
	for _, sub := range s.subs {
		out = append(out, *sub)
	}
	return out
}

func (s *Store) DeleteSubscription(endpoint string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, sub := range s.subs {
		if sub.Endpoint == endpoint {
			id := sub.ID
			s.subs = append(s.subs[:i], s.subs[i+1:]...)
			s.append(&journalRec{T: "sub_del", ID: id})
			return
		}
	}
}

func (s *Store) SubscriptionCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.subs)
}