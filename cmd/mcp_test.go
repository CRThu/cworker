package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpserver "cworker/pkg/mcp"
)

func TestCmd_MCPLifecycle(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("USERPROFILE", tempDir)

	prevDataDir := mcpDataDir
	prevPublicURL := mcpPublicURL
	prevBind := mcpBindAddr
	prevRestart := mcpRestart
	prevRedirects := mcpClientRedirectURIs
	prevAllowAny := mcpAllowAnyRedirectURI
	t.Cleanup(func() {
		mcpDataDir = prevDataDir
		mcpPublicURL = prevPublicURL
		mcpBindAddr = prevBind
		mcpRestart = prevRestart
		mcpClientRedirectURIs = prevRedirects
		mcpAllowAnyRedirectURI = prevAllowAny
	})

	// 0. 确认 sibling 命令的 --bind 未互相覆盖默认值
	if mcpBindAddr != mcpserver.DefaultBindAddr || mcpServeBindAddr != "" {
		t.Fatalf("unexpected initial bind vars: enable=%q serve=%q", mcpBindAddr, mcpServeBindAddr)
	}

	dataDir := filepath.Join(tempDir, ".cworker")
	mcpDataDir = dataDir
	mcpPublicURL = "https://mcp.example.com"
	mcpBindAddr = "127.0.0.1:19002"
	mcpRestart = false

	// 1. enable（先验证非法 public_url 拒绝，再正常开启）
	mcpPublicURL = "http://mcp.example.com"
	if err := mcpEnableCmd.RunE(mcpEnableCmd, nil); err == nil {
		t.Fatal("expected error for non-https public_url")
	}
	mcpPublicURL = "https://mcp.example.com"
	var out bytes.Buffer
	mcpEnableCmd.SetOut(&out)
	if err := mcpEnableCmd.RunE(mcpEnableCmd, nil); err != nil {
		t.Fatalf("mcpEnableCmd failed: %v", err)
	}
	if !strings.Contains(out.String(), "https://mcp.example.com/mcp") {
		t.Fatalf("unexpected enable output: %s", out.String())
	}

	// 2. status
	out.Reset()
	mcpStatusCmd.SetOut(&out)
	if err := mcpStatusCmd.RunE(mcpStatusCmd, nil); err != nil {
		t.Fatalf("mcpStatusCmd failed: %v", err)
	}
	if !strings.Contains(out.String(), "ENABLED") {
		t.Fatalf("expected ENABLED in status, got %s", out.String())
	}

	// 3. client add（无 --redirect-uri 且未显式 --allow-any-redirect-uri 必须拒绝）
	mcpClientRedirectURIs = nil
	mcpAllowAnyRedirectURI = false
	if err := mcpClientAddCmd.RunE(mcpClientAddCmd, []string{"gemini"}); err == nil {
		t.Fatal("expected error when neither --redirect-uri nor --allow-any-redirect-uri provided")
	}
	// 带 --redirect-uri 白名单创建
	out.Reset()
	mcpClientRedirectURIs = []string{"https://gemini.google.com/oauth/callback"}
	mcpClientAddCmd.SetOut(&out)
	if err := mcpClientAddCmd.RunE(mcpClientAddCmd, []string{"gemini"}); err != nil {
		t.Fatalf("mcpClientAddCmd failed: %v", err)
	}
	addOut := out.String()
	if !strings.Contains(addOut, "Client ID:") || !strings.Contains(addOut, "Client Secret:") {
		t.Fatalf("expected credentials printed once, got %s", addOut)
	}

	// 预置该客户端的 token，验证 client remove 会级联清理
	store := mcpserver.NewConfigStore(dataDir)
	clients, err := store.ListClients()
	if err != nil || len(clients) != 1 {
		t.Fatalf("expected 1 client, got %+v err=%v", clients, err)
	}
	tokStore := mcpserver.NewTokenStore(dataDir)
	acc, _, _, err := tokStore.IssuePair(clients[0].ClientID, "mcp", "", time.Now())
	if err != nil {
		t.Fatalf("IssuePair failed: %v", err)
	}

	// 4. client list (绝不泄露密钥)
	out.Reset()
	mcpClientListCmd.SetOut(&out)
	if err := mcpClientListCmd.RunE(mcpClientListCmd, nil); err != nil {
		t.Fatalf("mcpClientListCmd failed: %v", err)
	}
	if !strings.Contains(out.String(), "gemini") || !strings.Contains(out.String(), clients[0].ClientID) {
		t.Fatalf("unexpected list output: %s", out.String())
	}

	// 5. client remove (级联吊销 token)
	out.Reset()
	mcpClientRemoveCmd.SetOut(&out)
	if err := mcpClientRemoveCmd.RunE(mcpClientRemoveCmd, []string{"gemini"}); err != nil {
		t.Fatalf("mcpClientRemoveCmd failed: %v", err)
	}
	if _, ok, err := tokStore.LookupAccessToken(acc, time.Now()); err != nil || ok {
		t.Fatalf("expected token purged on client remove, ok=%v err=%v", ok, err)
	}

	// 6. disable
	out.Reset()
	mcpDisableCmd.SetOut(&out)
	if err := mcpDisableCmd.RunE(mcpDisableCmd, nil); err != nil {
		t.Fatalf("mcpDisableCmd failed: %v", err)
	}
	cfg, err := store.Load()
	if err != nil || cfg.Enabled {
		t.Fatalf("expected disabled after mcpDisableCmd, cfg=%+v err=%v", cfg, err)
	}

	// 7. 确认已移除 ls / rm 冗余别名，且 sibling --bind flag 未互相覆盖
	if len(mcpClientListCmd.Aliases) != 0 || len(mcpClientRemoveCmd.Aliases) != 0 {
		t.Fatalf("expected no ls/rm aliases, got list=%v remove=%v", mcpClientListCmd.Aliases, mcpClientRemoveCmd.Aliases)
	}
	if mcpEnableCmd.Flags().Lookup("bind").DefValue != mcpserver.DefaultBindAddr || mcpServeCmd.Flags().Lookup("bind").DefValue != "" {
		t.Fatalf("unexpected bind flag defaults: enable=%q serve=%q", mcpEnableCmd.Flags().Lookup("bind").DefValue, mcpServeCmd.Flags().Lookup("bind").DefValue)
	}
}

func TestFirewallPortHelpers(t *testing.T) {
	if got := resolveFirewallPorts(0, 0); got != "19000" {
		t.Fatalf("got %q, want 19000", got)
	}
	if got := resolveFirewallPorts(19000, 19002); got != "19000,19002" {
		t.Fatalf("got %q, want 19000,19002", got)
	}
	if got := resolveFirewallPorts(19002, 19002); got != "19002" {
		t.Fatalf("duplicate port should dedupe, got %q", got)
	}
	if p, loop, err := parseBindPort("127.0.0.1:19002"); err != nil || p != 19002 || !loop {
		t.Fatalf("unexpected parseBindPort(loopback): p=%d loop=%v err=%v", p, loop, err)
	}
	if p, loop, err := parseBindPort("0.0.0.0:29002"); err != nil || p != 29002 || loop {
		t.Fatalf("unexpected parseBindPort(non-loopback): p=%d loop=%v err=%v", p, loop, err)
	}
}
