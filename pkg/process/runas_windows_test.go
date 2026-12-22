//go:build windows

package process

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cworker/pkg/protocol"
	"golang.org/x/sys/windows"
)

func TestFindTargetSession(t *testing.T) {
	sessions := []userSession{
		{SessionID: 0, User: "SYSTEM", State: windows.WTSActive},
		{SessionID: 1, User: "", State: windows.WTSActive},
		{SessionID: 2, Domain: "WORK", User: "Alice", State: windows.WTSActive},
		{SessionID: 3, Domain: "WORK", User: "Bob", State: windows.WTSDisconnected},
	}

	t.Run("wildcard picks single active session ignoring session 0 and empty user", func(t *testing.T) {
		got, err := findTargetSession(protocol.ActiveUserSession, sessions)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.SessionID != 2 || got.User != "Alice" {
			t.Fatalf("got %+v, want session 2 Alice", got)
		}
	})

	t.Run("wildcard errors on multiple active sessions", func(t *testing.T) {
		multi := []userSession{
			{SessionID: 2, Domain: "PC", User: "Bob", State: windows.WTSActive},
			{SessionID: 3, Domain: "PC", User: "Alice", State: windows.WTSActive},
		}
		_, err := findTargetSession(protocol.ActiveUserSession, multi)
		if err == nil {
			t.Fatal("expected error for multiple active sessions")
		}
		if !strings.Contains(err.Error(), "PC\\Alice") || !strings.Contains(err.Error(), "PC\\Bob") || !strings.Contains(err.Error(), "--user=") {
			t.Fatalf("error missing candidates or hint: %v", err)
		}
	})

	t.Run("wildcard falls back to single disconnected session for closed RDP", func(t *testing.T) {
		discOnly := []userSession{
			{SessionID: 0, User: "SYSTEM", State: windows.WTSActive},
			{SessionID: 4, Domain: "WS", User: "Carrot", State: windows.WTSDisconnected},
		}
		got, err := findTargetSession(protocol.ActiveUserSession, discOnly)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.SessionID != 4 || got.User != "Carrot" {
			t.Fatalf("got %+v, want session 4 Carrot", got)
		}
	})

	t.Run("wildcard errors on multiple disconnected sessions when no active session", func(t *testing.T) {
		discMulti := []userSession{
			{SessionID: 4, Domain: "WS", User: "Alice", State: windows.WTSDisconnected},
			{SessionID: 5, Domain: "WS", User: "Bob", State: windows.WTSDisconnected},
		}
		_, err := findTargetSession(protocol.ActiveUserSession, discMulti)
		if err == nil || !strings.Contains(err.Error(), "--user=") {
			t.Fatalf("expected multi-session error with hint, got: %v", err)
		}
	})

	t.Run("wildcard errors when no logged-in sessions exist", func(t *testing.T) {
		_, err := findTargetSession(protocol.ActiveUserSession, []userSession{{SessionID: 0, User: "SYSTEM", State: windows.WTSActive}})
		if err == nil {
			t.Fatal("expected error when no logged-in user session exists")
		}
	})

	t.Run("explicit username matches case-insensitively across active and disconnected", func(t *testing.T) {
		got, err := findTargetSession("bob", sessions)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.SessionID != 3 || got.displayName() != `WORK\Bob` {
			t.Fatalf("got %+v, want session 3 WORK\\Bob", got)
		}
	})

	t.Run("explicit domain username disambiguates duplicate names", func(t *testing.T) {
		dup := []userSession{
			{SessionID: 2, Domain: "DOMA", User: "Alice", State: windows.WTSActive},
			{SessionID: 3, Domain: "DOMB", User: "Alice", State: windows.WTSDisconnected},
		}
		if _, err := findTargetSession("alice", dup); err == nil || !strings.Contains(err.Error(), `DOMAIN\User`) {
			t.Fatalf("expected ambiguity error, got: %v", err)
		}
		got, err := findTargetSession(`domb\alice`, dup)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.SessionID != 3 {
			t.Fatalf("got session %d, want 3", got.SessionID)
		}
	})

	t.Run("explicit missing username lists available sessions", func(t *testing.T) {
		_, err := findTargetSession("charlie", sessions)
		if err == nil || !strings.Contains(err.Error(), `WORK\Alice`) || !strings.Contains(err.Error(), `WORK\Bob`) {
			t.Fatalf("expected missing-user error listing sessions, got: %v", err)
		}
	})

	t.Run("duplicate exact domain username shows session details instead of DOMAIN\\User hint", func(t *testing.T) {
		dupExact := []userSession{
			{SessionID: 2, Domain: "DOMA", User: "Alice", State: windows.WTSActive},
			{SessionID: 5, Domain: "DOMA", User: "Alice", State: windows.WTSDisconnected},
		}
		_, err := findTargetSession(`DOMA\Alice`, dupExact)
		if err == nil {
			t.Fatal("expected ambiguity error for duplicate exact DOMAIN\\User sessions")
		}
		if strings.Contains(err.Error(), `specify DOMAIN\User`) {
			t.Fatalf("should not suggest DOMAIN\\User when caller already provided it: %v", err)
		}
		if !strings.Contains(err.Error(), "session 2") || !strings.Contains(err.Error(), "session 5") {
			t.Fatalf("error should include session IDs: %v", err)
		}
	})
}

func TestMatchCurrentUser(t *testing.T) {
	if !matchCurrentUser("alice", "Alice", "PC") {
		t.Fatal("case-insensitive username should match")
	}
	if matchCurrentUser("*", "Alice", "PC") {
		t.Fatal("non-SYSTEM wildcard '*' must not match current user (P1-6)")
	}
	if !matchCurrentUser(`pc\alice`, "Alice", "PC") {
		t.Fatal("case-insensitive domain\\user should match")
	}
	if matchCurrentUser(`other\alice`, "Alice", "PC") {
		t.Fatal("different domain must not match")
	}
	if matchCurrentUser("bob", "Alice", "PC") {
		t.Fatal("different username must not match")
	}
}

func TestEncodeEnvBlock(t *testing.T) {
	block, err := encodeEnvBlock([]string{"FOO=bar", "", "BAD\x00VAL=1", "BAZ=qux"})
	if err != nil {
		t.Fatalf("encodeEnvBlock failed: %v", err)
	}
	if len(block) < 2 || block[len(block)-1] != 0 || block[len(block)-2] != 0 {
		t.Fatalf("env block must end with double NUL: %v", block)
	}
	var parts []string
	start := 0
	for i := 0; i < len(block); i++ {
		if block[i] == 0 {
			if i == start {
				break
			}
			parts = append(parts, windows.UTF16ToString(block[start:i]))
			start = i + 1
		}
	}
	if len(parts) != 2 || parts[0] != "FOO=bar" || parts[1] != "BAZ=qux" {
		t.Fatalf("got env parts %v, want [FOO=bar BAZ=qux]", parts)
	}
}

func TestStartJobAsCurrentUserNonSystem(t *testing.T) {
	isSystem, _, curUser, err := isCurrentProcessLocalSystem()
	if err != nil {
		t.Fatalf("isCurrentProcessLocalSystem failed: %v", err)
	}
	if isSystem {
		t.Skip("test expects non-SYSTEM user context to verify passthrough semantics")
	}

	logRoot := t.TempDir()
	// P1-6: 非 SYSTEM 模式下 "*" 通配必须显式报错，且不残留空任务目录
	if _, err := StartJob(protocol.RunJobRequest{
		Command: "echo nope",
		User:    protocol.ActiveUserSession,
	}, "job-user-star-deny", "test-node", logRoot); err == nil {
		t.Fatal("expected error when non-SYSTEM worker receives user='*'")
	}
	if _, err := os.Stat(filepath.Join(logRoot, "jobs", "job-user-star-deny")); !os.IsNotExist(err) {
		t.Fatalf("expected no orphan job dir on failed user lookup, err=%v", err)
	}

	// 显式匹配自身用户名应允许直通执行
	job, err := StartJob(protocol.RunJobRequest{
		Command: "echo user-passthrough-ok",
		User:    curUser,
	}, "job-user-pass", "test-node", logRoot)
	if err != nil {
		t.Fatalf("StartJob with --user failed: %v", err)
	}
	if !job.WaitExit(5 * time.Second) {
		t.Fatal("job did not exit in time")
	}
	info := job.GetInfo()
	if info.Status != protocol.JobStatusCompleted || info.ExitCode != 0 {
		t.Fatalf("unexpected status=%s exit=%d", info.Status, info.ExitCode)
	}
	if !strings.Contains(strings.ToLower(info.User), strings.ToLower(curUser)) {
		t.Fatalf("expected job.User to contain %q, got %q", curUser, info.User)
	}

	// 非 SYSTEM 模式下指定其他不存在用户必须显式报错
	if _, err := StartJob(protocol.RunJobRequest{
		Command: "echo nope",
		User:    "nonexistent_other_user_xyz",
	}, "job-user-deny", "test-node", logRoot); err == nil {
		t.Fatal("expected error when non-SYSTEM worker tries to switch to another user")
	}
}

func TestStartProcessAsUserSmoke(t *testing.T) {
	var curTok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &curTok); err != nil {
		t.Fatalf("OpenProcessToken failed: %v", err)
	}
	defer curTok.Close()

	var primary windows.Token
	const desiredAccess = windows.TOKEN_ASSIGN_PRIMARY | windows.TOKEN_DUPLICATE | windows.TOKEN_QUERY | windows.TOKEN_ADJUST_DEFAULT | windows.TOKEN_ADJUST_SESSIONID
	if err := windows.DuplicateTokenEx(curTok, desiredAccess, nil, windows.SecurityImpersonation, windows.TokenPrimary, &primary); err != nil {
		t.Fatalf("DuplicateTokenEx failed: %v", err)
	}
	defer primary.Close()

	spec, err := resolveShellSpec(protocol.RunJobRequest{Command: "echo runas-ok & exit /b 7"})
	if err != nil {
		t.Fatalf("resolveShellSpec failed: %v", err)
	}
	jobObj, err := CreateJobObject("cworker-test-runas-" + t.Name())
	if err != nil {
		t.Fatalf("CreateJobObject failed: %v", err)
	}
	defer jobObj.Close()

	var out bytes.Buffer
	proc, dir, err := startProcessAsUser(primary, spec, t.TempDir(), jobObj, &out)
	if err != nil {
		// 非特权进程无 SeAssignPrimaryTokenPrivilege 时，CreateProcessAsUser 对自身主令牌仍通常允许；若被策略拒绝则明确报错
		t.Fatalf("startProcessAsUser failed: %v", err)
	}
	if !filepath.IsAbs(dir) {
		t.Fatalf("expected absolute working dir, got %q", dir)
	}
	code, err := proc.wait()
	if err != nil {
		t.Fatalf("proc.wait failed: %v", err)
	}
	if code != 7 {
		t.Fatalf("got exit code %d, want 7 (output: %q)", code, out.String())
	}
	if !strings.Contains(out.String(), "runas-ok") {
		t.Fatalf("expected stdout to contain runas-ok, got %q", out.String())
	}

	// 验证空 reqDir 默认落入用户 Profile 目录而非 System32
	out.Reset()
	proc2, profileDir, err := startProcessAsUser(primary, spec, "", jobObj, &out)
	if err != nil {
		t.Fatalf("startProcessAsUser with default profile dir failed: %v", err)
	}
	wantProfile, err := primary.GetUserProfileDirectory()
	if err != nil {
		t.Fatalf("GetUserProfileDirectory failed: %v", err)
	}
	if !strings.EqualFold(profileDir, wantProfile) {
		t.Fatalf("got default dir %q, want %q", profileDir, wantProfile)
	}
	if code2, err := proc2.wait(); err != nil || code2 != 7 {
		t.Fatalf("unexpected second wait: code=%d err=%v", code2, err)
	}

	// 验证 token.Environ(false) 不泄漏父进程私有环境变量
	t.Setenv("CWORKER_ENV_ISOLATION_SECRET", "must-not-leak-to-child")
	specEnv, err := resolveShellSpec(protocol.RunJobRequest{Command: "echo ENV=[%CWORKER_ENV_ISOLATION_SECRET%]"})
	if err != nil {
		t.Fatalf("resolveShellSpec failed: %v", err)
	}
	out.Reset()
	procEnv, _, err := startProcessAsUser(primary, specEnv, t.TempDir(), jobObj, &out)
	if err != nil {
		t.Fatalf("startProcessAsUser env test failed: %v", err)
	}
	if _, err := procEnv.wait(); err != nil {
		t.Fatalf("procEnv.wait failed: %v", err)
	}
	if strings.Contains(out.String(), "must-not-leak-to-child") {
		t.Fatalf("parent env leaked into child process: %q", out.String())
	}

	// 验证纯空白 user 显式报错，绝不回退 SYSTEM
	if _, _, err := resolveUserLaunch("   "); err == nil {
		t.Fatal("expected error for whitespace-only targetUser")
	}
	// 验证空 user 直接返回零令牌直通
	if tok, u, err := resolveUserLaunch(""); err != nil || tok != 0 || u != "" {
		t.Fatalf("expected (0, \"\", nil) for empty targetUser, got (%v, %q, %v)", tok, u, err)
	}
}
