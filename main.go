package main

// notifyd —— 自建通知服务，单文件二进制，零外部依赖。

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // 把时区库编进二进制，scratch 镜像里也能按 TZ 显示本地时间
)

var version = "1.0.0"

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	var (
		listen      = flag.String("listen", envOr("LISTEN", ":"+envOr("PORT", "8080")), "监听地址，如 :8080")
		dataDir     = flag.String("data", envOr("DATA_DIR", "./data"), "数据目录")
		adminToken  = flag.String("admin-token", envOr("ADMIN_TOKEN", ""), "管理令牌，留空自动生成")
		retention   = flag.Int("retention", envInt("RETENTION_DAYS", 0), "消息保留天数，0 表示永久")
		maxMessages = flag.Int("max-messages", envInt("MAX_MESSAGES", 5000), "内存中保留的最大消息数")
		vapidKey    = flag.String("vapid-key", envOr("VAPID_PRIVATE_KEY", ""), "VAPID 私钥 PEM，留空自动生成")
		vapidSub    = flag.String("vapid-subject", envOr("VAPID_SUBJECT", "mailto:admin@example.com"), "VAPID 联系邮箱")
		healthcheck = flag.Bool("healthcheck", false, "探测本机服务是否健康，供容器健康检查用")
		showVersion = flag.Bool("version", false, "打印版本号")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("notifyd %s\n", version)
		return
	}

	if *healthcheck {
		os.Exit(probe(*listen))
	}

	dir, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("数据目录不合法: %v", err)
	}

	st, err := OpenStore(dir, *maxMessages)
	if err != nil {
		fatal("打开数据目录失败: %v", err)
	}
	defer st.Close()

	token := *adminToken
	if token == "" {
		token = loadAdminToken(dir)
	}

	push, err := NewPusher(dir, *vapidKey, *vapidSub, st)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[notifyd] 手机推送不可用: %v\n", err)
		push = nil
	}

	srv := NewServer(st, token, *retention, push)

	// 定期清理过期消息
	if *retention > 0 {
		go func() {
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			for {
				if n := st.Prune(*retention); n > 0 {
					fmt.Printf("[notifyd] 清理过期消息 %d 条\n", n)
				}
				<-t.C
			}
		}()
	}

	httpSrv := &http.Server{
		Addr:              *listen,
		Handler:           srv.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	printBanner(*listen, dir, token, push)

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-errCh:
		fatal("服务启动失败: %v", err)
	case <-stop:
		fmt.Println("\n[notifyd] 收到退出信号，正在关闭…")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
}

func printBanner(addr, dir, token string, push *Pusher) {
	fmt.Printf("notifyd %s\n", version)
	fmt.Printf("  监听     %s\n", addr)
	fmt.Printf("  数据目录 %s\n", dir)
	fmt.Printf("  管理令牌 %s\n", token)
	if push != nil {
		fmt.Printf("  推送公钥 %s\n", push.PublicKey)
	} else {
		fmt.Println("  手机推送 已关闭")
	}
	fmt.Println("  网页入口 http://127.0.0.1" + portSuffix(addr) + "/")
}

func portSuffix(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return addr[i:]
	}
	return ":8080"
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// loadAdminToken 优先读环境变量，其次读文件，都没有就生成一份
func loadAdminToken(dir string) string {
	path := filepath.Join(dir, "admin_token.txt")
	if b, err := os.ReadFile(path); err == nil {
		if t := strings.TrimSpace(string(b)); t != "" {
			return t
		}
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		fatal("生成管理令牌失败: %v", err)
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "[notifyd] 管理令牌写入失败（不影响运行）: %v\n", err)
	}
	return token
}

// probe 供容器 HEALTHCHECK 调用
func probe(addr string) int {
	port := "8080"
	if i := strings.LastIndex(addr, ":"); i >= 0 && i < len(addr)-1 {
		port = addr[i+1:]
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/api/health")
	if err != nil {
		fmt.Fprintf(os.Stderr, "健康检查失败: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[notifyd] "+format+"\n", args...)
	os.Exit(1)
}