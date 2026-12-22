package mcp

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestValidatePublicURL(t *testing.T) {
	valid := map[string]string{
		"https://mcp.example.com":         "https://mcp.example.com",
		"HTTPS://MCP.EXAMPLE.COM/":        "https://mcp.example.com",
		"https://mcp.example.com:8443":    "https://mcp.example.com:8443",
		"http://127.0.0.1:19002":          "http://127.0.0.1:19002",
		"http://localhost:19002/":         "http://localhost:19002",
		"http://[::1]:19002":              "http://[::1]:19002",
	}
	for input, want := range valid {
		got, err := ValidatePublicURL(input)
		if err != nil {
			t.Errorf("ValidatePublicURL(%q) unexpected error: %v", input, err)
			continue
		}
		if got != want {
			t.Errorf("ValidatePublicURL(%q) = %q, want %q", input, got, want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"http://mcp.example.com",
		"http://192.168.1.10:19002",
		"ftp://mcp.example.com",
		"https://mcp.example.com/mcp",
		"https://user:pass@mcp.example.com",
		"https://mcp.example.com?foo=bar",
		"https://mcp.example.com#frag",
		"https://",
		"https://:443",
		"not-a-url",
	}
	for _, input := range invalid {
		if got, err := ValidatePublicURL(input); err == nil {
			t.Errorf("ValidatePublicURL(%q) expected error, got %q", input, got)
		}
	}
}

func TestValidateBindAddr(t *testing.T) {
	got, err := ValidateBindAddr("")
	if err != nil || got != DefaultBindAddr {
		t.Fatalf("empty bind = (%q, %v), want (%q, nil)", got, err, DefaultBindAddr)
	}
	if got, err := ValidateBindAddr("127.0.0.1:19002"); err != nil || got != "127.0.0.1:19002" {
		t.Fatalf("valid bind failed: %q, %v", got, err)
	}
	if _, err := ValidateBindAddr("127.0.0.1"); err == nil {
		t.Fatal("expected error for bind without port")
	}
}

func TestConfigStore_LifecycleAndHotReload(t *testing.T) {
	dir := t.TempDir()
	store := NewConfigStore(dir)

	// 文件不存在时返回禁用默认配置
	cfg, err := store.Load()
	if err != nil {
		t.Fatalf("Load non-existent failed: %v", err)
	}
	if cfg.Enabled || cfg.Bind != DefaultBindAddr {
		t.Fatalf("unexpected default cfg: %+v", cfg)
	}

	// Enable
	cfg, err = store.Enable("https://mcp.example.com/", "127.0.0.1:19002")
	if err != nil {
		t.Fatalf("Enable failed: %v", err)
	}
	if !cfg.Enabled || cfg.PublicURL != "https://mcp.example.com" || cfg.Bind != "127.0.0.1:19002" {
		t.Fatalf("unexpected enabled cfg: %+v", cfg)
	}

	// AddClient 默认要求 --redirect-uri 或显式 AllowAnyRedirect
	if _, err := store.AddClient("missing-redirect", AddClientOptions{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig when redirect_uri omitted, got %v", err)
	}
	gen, err := store.AddClient("gemini", AddClientOptions{AllowAnyRedirect: true})
	if err != nil {
		t.Fatalf("AddClient failed: %v", err)
	}
	if !strings.HasPrefix(gen.ClientID, "cw_") || len(gen.ClientSecret) != 64 {
		t.Fatalf("unexpected generated credentials format: id=%q secretLen=%d", gen.ClientID, len(gen.ClientSecret))
	}

	// 落盘内容绝对不能包含明文 secret
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatalf("read config file failed: %v", err)
	}
	if strings.Contains(string(raw), gen.ClientSecret) {
		t.Fatal("plaintext client_secret leaked into mcp.json")
	}
	if !strings.Contains(string(raw), secretHashPrefix) {
		t.Fatal("expected hashed secret in mcp.json")
	}

	// 重复 label 拒绝
	if _, err := store.AddClient("Gemini", AddClientOptions{AllowAnyRedirect: true}); !errors.Is(err, ErrClientExists) {
		t.Fatalf("expected ErrClientExists, got %v", err)
	}

	// 另一个 store 实例（模拟运行中的服务）热加载验证
	reader := NewConfigStore(dir)
	ok, err := reader.VerifyClientSecret(gen.ClientID, gen.ClientSecret)
	if err != nil || !ok {
		t.Fatalf("VerifyClientSecret valid failed: ok=%v err=%v", ok, err)
	}
	if ok, _ := reader.VerifyClientSecret(gen.ClientID, "wrong-secret"); ok {
		t.Fatal("VerifyClientSecret accepted wrong secret")
	}
	if ok, _ := reader.VerifyClientSecret("unknown", gen.ClientSecret); ok {
		t.Fatal("VerifyClientSecret accepted unknown client")
	}

	// ListClients 不包含哈希
	views, err := reader.ListClients()
	if err != nil || len(views) != 1 || views[0].ClientID != gen.ClientID || views[0].Label != "gemini" {
		t.Fatalf("unexpected views: %+v, err=%v", views, err)
	}

	// 外部写入新客户端（模拟另一个 CLI 进程免重启立即热加载，无需 sleep 等待 mtime）
	gen2, err := store.AddClient("claude", AddClientOptions{RedirectURIs: []string{"https://claude.ai/api/mcp/auth_callback"}})
	if err != nil {
		t.Fatalf("AddClient claude failed: %v", err)
	}
	if has, err := reader.HasClient(gen2.ClientID); err != nil || !has {
		t.Fatalf("reader did not hot-reload new client: has=%v err=%v", has, err)
	}
	rec2, ok, err := reader.GetClient(gen2.ClientID)
	if err != nil || !ok || len(rec2.RedirectURIs) != 1 || rec2.RedirectURIs[0] != "https://claude.ai/api/mcp/auth_callback" {
		t.Fatalf("unexpected redirect_uris saved: %+v ok=%v err=%v", rec2, ok, err)
	}

	// 同长度立即覆盖配置校验 SHA-256 缓存不返回陈旧值
	if _, err := store.Enable("https://aaa.example.com", "127.0.0.1:19002"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Enable("https://bbb.example.com", "127.0.0.1:19002"); err != nil {
		t.Fatal(err)
	}
	reloaded, err := reader.Load()
	if err != nil || reloaded.PublicURL != "https://bbb.example.com" {
		t.Fatalf("stale cache detected on same-size overwrite: %+v err=%v", reloaded, err)
	}

	// 按 label 移除
	removedID, removedLabel, err := store.RemoveClient("gemini")
	if err != nil || removedID != gen.ClientID || removedLabel != "gemini" {
		t.Fatalf("RemoveClient by label failed: id=%q label=%q err=%v", removedID, removedLabel, err)
	}
	if has, _ := reader.HasClient(gen.ClientID); has {
		t.Fatal("reader did not hot-reload client removal")
	}

	// 按 client_id 移除
	if _, _, err := store.RemoveClient(gen2.ClientID); err != nil {
		t.Fatalf("RemoveClient by id failed: %v", err)
	}
	if _, _, err := store.RemoveClient("non-existent"); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("expected ErrClientNotFound, got %v", err)
	}

	// Disable 保留结构
	cfg, err = store.Disable()
	if err != nil || cfg.Enabled {
		t.Fatalf("Disable failed: %+v, err=%v", cfg, err)
	}
}

func TestConfigStore_CorruptedFileReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(path, []byte("{bad-json"), 0600); err != nil {
		t.Fatal(err)
	}
	store := NewConfigStore(dir)
	if _, err := store.Load(); err == nil {
		t.Fatal("expected parse error for corrupted mcp.json")
	}

	// P1-1: 0 字节或纯空白文件必须返回解析错误，绝不能误判为空配置清空活跃 token
	for _, raw := range []string{"", "   \n\t "} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Load(); err == nil {
			t.Fatalf("expected error for empty/whitespace mcp.json (%q)", raw)
		}
	}
}

func TestParseTrustedProxies(t *testing.T) {
	nets := ParseTrustedProxies([]string{"127.0.0.1", "172.19.0.0/16", "invalid-entry", "::1", ""})
	if len(nets) != 3 {
		t.Fatalf("expected 3 valid proxy entries, got %d", len(nets))
	}
}

func TestConfigStore_ConcurrentMultiInstanceUpdates(t *testing.T) {
	dir := t.TempDir()
	const workers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			s := NewConfigStore(dir)
			_, err := s.AddClient("client-"+string(rune('a'+idx)), AddClientOptions{RedirectURIs: []string{"https://example.com/cb"}})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent AddClient failed: %v", err)
	}
	views, err := NewConfigStore(dir).ListClients()
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != workers {
		t.Fatalf("lost update detected: got %d clients, want %d", len(views), workers)
	}
}
