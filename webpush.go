package main

// Web Push：只用标准库实现 VAPID(JWT/ES256) + RFC 8291 加密（aes128gcm）。
// 这样手机装到主屏幕后，App 关掉也能收到通知，而且不用引入任何第三方模块。

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Pusher struct {
	priv      *ecdsa.PrivateKey
	PublicKey string // base64url，未压缩点，65 字节
	Subject   string
	client    *http.Client
	st        *Store
}

func b64decode(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "-", "+")
	s = strings.ReplaceAll(s, "_", "/")
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return base64.StdEncoding.DecodeString(s)
}

func b64encode(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// NewPusher 载入或生成 VAPID 密钥。keyPEM 非空则优先用环境变量里给的。
func NewPusher(dir, keyPEM, subject string, st *Store) (*Pusher, error) {
	if strings.EqualFold(os.Getenv("PUSH_DISABLED"), "1") ||
		strings.EqualFold(os.Getenv("PUSH_DISABLED"), "true") {
		return nil, nil
	}

	var priv *ecdsa.PrivateKey

	switch {
	case strings.TrimSpace(keyPEM) != "":
		p, err := parseVapidPEM(strings.ReplaceAll(keyPEM, `\n`, "\n"))
		if err != nil {
			return nil, fmt.Errorf("VAPID_PRIVATE_KEY 解析失败: %w", err)
		}
		priv = p
	default:
		path := filepath.Join(dir, "vapid.pem")
		if b, err := os.ReadFile(path); err == nil {
			p, err := parseVapidPEM(string(b))
			if err == nil {
				priv = p
			}
		}
		if priv == nil {
			gen, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			if err != nil {
				return nil, err
			}
			der, err := x509.MarshalPKCS8PrivateKey(gen)
			if err != nil {
				return nil, err
			}
			pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
			if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
				return nil, err
			}
			priv = gen
			fmt.Printf("[notifyd] 已生成 VAPID 密钥: %s\n", path)
		}
	}

	pub := elliptic.Marshal(elliptic.P256(), priv.X, priv.Y)
	return &Pusher{
		priv:      priv,
		PublicKey: b64encode(pub),
		Subject:   subject,
		client:    &http.Client{Timeout: 12 * time.Second},
		st:        st,
	}, nil
}

func parseVapidPEM(s string) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(s))
	if block == nil {
		return nil, fmt.Errorf("不是合法的 PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	priv, ok := key.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("不是 ECDSA 私钥")
	}
	return priv, nil
}

// jwt 生成 VAPID 用的 ES256 JWT
func (p *Pusher) jwt(audience string) (string, error) {
	header := b64encode([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, err := json.Marshal(map[string]any{
		"aud": audience,
		"exp": time.Now().Add(12 * time.Hour).Unix(),
		"sub": p.Subject,
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + b64encode(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, p.priv, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signingInput + "." + b64encode(sig), nil
}

// encryptRecord 按 RFC 8291 加密一条记录，salt 和临时私钥可注入以便对照测试向量
func encryptRecord(uaPub, auth, salt, plaintext []byte, asPriv *ecdh.PrivateKey) ([]byte, error) {
	uaKey, err := ecdh.P256().NewPublicKey(uaPub)
	if err != nil {
		return nil, fmt.Errorf("p256dh 不合法: %w", err)
	}
	secret, err := asPriv.ECDH(uaKey)
	if err != nil {
		return nil, err
	}
	asPub := asPriv.PublicKey().Bytes()

	info := append([]byte("WebPush: info\x00"), uaPub...)
	info = append(info, asPub...)

	ikm, err := hkdf.Key(sha256.New, secret, auth, string(info), 32)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	record := append(append([]byte{}, plaintext...), 0x02) // 最后一条记录的分隔符
	ciphertext := gcm.Seal(nil, nonce, record, nil)

	var buf bytes.Buffer
	buf.Write(salt)
	var rs [4]byte
	binary.BigEndian.PutUint32(rs[:], 4096)
	buf.Write(rs[:])
	buf.WriteByte(byte(len(asPub)))
	buf.Write(asPub)
	buf.Write(ciphertext)
	return buf.Bytes(), nil
}

type pushPayload struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	App      string `json:"app"`
	Priority int    `json:"priority"`
	URL      string `json:"url"`
	ID       int64  `json:"id"`
}

// Send 给所有订阅端群发，失败不影响主流程
func (p *Pusher) Send(m Message) {
	if p == nil {
		return
	}
	subs := p.st.Subscriptions()
	if len(subs) == 0 {
		return
	}
	link, _ := m.Extras["url"].(string)
	if link == "" {
		link, _ = m.Extras["click"].(string)
	}
	if link == "" {
		link = "/"
	}
	body := m.Message
	if len(body) > 400 {
		body = body[:400]
	}
	title := m.Title
	if title == "" {
		title = m.AppName
	}
	payload, err := json.Marshal(pushPayload{
		Title: title, Body: body, App: m.AppName, Priority: m.Priority, URL: link, ID: m.ID,
	})
	if err != nil {
		return
	}

	for _, sub := range subs {
		sub := sub
		go p.sendOne(sub, payload)
	}
}

func (p *Pusher) sendOne(sub Subscription, payload []byte) {
	uaPub, err := b64decode(sub.P256dh)
	if err != nil || len(uaPub) != 65 {
		return
	}
	auth, err := b64decode(sub.Auth)
	if err != nil || len(auth) != 16 {
		return
	}
	asPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return
	}
	body, err := encryptRecord(uaPub, auth, salt, payload, asPriv)
	if err != nil {
		return
	}

	u, err := url.Parse(sub.Endpoint)
	if err != nil {
		return
	}
	aud := u.Scheme + "://" + u.Host
	jwt, err := p.jwt(aud)
	if err != nil {
		return
	}

	req, err := http.NewRequest(http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", "86400")
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+p.PublicKey)

	resp, err := p.client.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		p.st.DeleteSubscription(sub.Endpoint) // 端点过期，清掉
	}
}

// VapidPublicKey 给命令行打印用
func (p *Pusher) VapidPublicKey() string {
	if p == nil {
		return ""
	}
	return p.PublicKey
}