//go:build windows

package process

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"cworker/pkg/protocol"
	"golang.org/x/sys/windows"
)

const (
	wtsCurrentServerHandle = 0
	wtsUserNameInfoClass   = 5
	wtsDomainNameInfoClass = 7
	pipeDrainTimeout       = 2 * time.Second
)

var (
	wtsapi32                       = windows.NewLazyDLL("wtsapi32.dll")
	procWTSQuerySessionInformation = wtsapi32.NewProc("WTSQuerySessionInformationW")
)

type userSession struct {
	SessionID uint32
	Domain    string
	User      string
	State     uint32
}

func (s userSession) displayName() string {
	if s.Domain != "" {
		return s.Domain + `\` + s.User
	}
	return s.User
}

// userProcess 封装通过 CreateProcessAsUser 启动的受管子进程及其管道回收生命周期
type userProcess struct {
	pid      int
	hProcess windows.Handle
	pipeDone chan struct{}
}

func (p *userProcess) wait() (int, error) {
	defer func() {
		if p.hProcess != 0 {
			_ = windows.CloseHandle(p.hProcess)
			p.hProcess = 0
		}
	}()

	// 先等受管主进程退出，再用有限超时排水管道，避免外部进程意外持有写端句柄时永久挂死 waitExit/StopAllJobs
	waitStatus, err := windows.WaitForSingleObject(p.hProcess, windows.INFINITE)
	if err != nil {
		return -1, fmt.Errorf("WaitForSingleObject failed: %w", err)
	}
	if waitStatus != windows.WAIT_OBJECT_0 {
		return -1, fmt.Errorf("unexpected wait status: %d", waitStatus)
	}
	var exitCode uint32
	if err := windows.GetExitCodeProcess(p.hProcess, &exitCode); err != nil {
		return -1, fmt.Errorf("GetExitCodeProcess failed: %w", err)
	}
	if p.pipeDone != nil {
		select {
		case <-p.pipeDone:
		case <-time.After(pipeDrainTimeout):
		}
	}
	return int(exitCode), nil
}

// findTargetSession 从已枚举的 WTS 会话中解析目标用户会话（纯函数，便于单测全分支覆盖）。
// 规则：
//   - target == "*"：优先匹配唯一 WTSActive 用户会话；若无活跃会话，再匹配唯一 WTSDisconnected 会话（兼容 RDP 断开但仍登录场景）；
//     存在 0 个或多个候选时显式报错，绝不静默回退 SYSTEM。
//   - target 为具体用户名：在 WTSActive | WTSDisconnected 中精确匹配（含 '\' 按 DOMAIN\User，不含 '\' 按 User，忽略大小写）。
func findTargetSession(target string, sessions []userSession) (userSession, error) {
	target = strings.TrimSpace(target)
	loggedIn := make([]userSession, 0, len(sessions))
	active := make([]userSession, 0, len(sessions))
	disconnected := make([]userSession, 0, len(sessions))

	for _, s := range sessions {
		if s.SessionID == 0 || strings.TrimSpace(s.User) == "" {
			continue
		}
		if s.State != windows.WTSActive && s.State != windows.WTSDisconnected {
			continue
		}
		loggedIn = append(loggedIn, s)
		if s.State == windows.WTSActive {
			active = append(active, s)
		} else {
			disconnected = append(disconnected, s)
		}
	}

	if target == protocol.ActiveUserSession {
		candidates := active
		if len(candidates) == 0 {
			candidates = disconnected
		}
		if len(candidates) == 0 {
			return userSession{}, errors.New("no logged-in user session found (log in a user first before using --user)")
		}
		if len(candidates) > 1 {
			return userSession{}, fmt.Errorf("multiple user sessions found (%s); specify one via --user=<username>", formatSessionNames(candidates))
		}
		return candidates[0], nil
	}

	matchDomain := strings.Contains(target, `\`)
	matches := make([]userSession, 0, 1)
	for _, s := range loggedIn {
		if matchDomain {
			if strings.EqualFold(s.displayName(), target) {
				matches = append(matches, s)
			}
		} else if strings.EqualFold(s.User, target) {
			matches = append(matches, s)
		}
	}

	if len(matches) == 0 {
		if len(loggedIn) == 0 {
			return userSession{}, fmt.Errorf("user %q is not logged in (no logged-in user sessions found)", target)
		}
		return userSession{}, fmt.Errorf("user %q not found in logged-in sessions (available: %s)", target, formatSessionNames(loggedIn))
	}
	if len(matches) > 1 {
		if matchDomain {
			return userSession{}, fmt.Errorf("user %q matches multiple logged-in sessions (%s); keep only one active session for this account", target, formatSessionDetails(matches))
		}
		return userSession{}, fmt.Errorf("user %q matches multiple sessions (%s); specify DOMAIN\\User", target, formatSessionNames(matches))
	}
	return matches[0], nil
}

func formatSessionNames(sessions []userSession) string {
	names := make([]string, 0, len(sessions))
	for _, s := range sessions {
		names = append(names, s.displayName())
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func formatSessionDetails(sessions []userSession) string {
	parts := make([]string, 0, len(sessions))
	for _, s := range sessions {
		state := "active"
		if s.State == windows.WTSDisconnected {
			state = "disconnected"
		}
		parts = append(parts, fmt.Sprintf("%s [session %d, %s]", s.displayName(), s.SessionID, state))
	}
	sort.Strings(parts)
	return strings.Join(parts, ", ")
}

func matchCurrentUser(target, currentUser, currentDomain string) bool {
	target = strings.TrimSpace(target)
	if target == "" || target == protocol.ActiveUserSession {
		return false
	}
	if strings.Contains(target, `\`) {
		full := currentUser
		if currentDomain != "" {
			full = currentDomain + `\` + currentUser
		}
		return strings.EqualFold(full, target)
	}
	return strings.EqualFold(currentUser, target)
}

// CanRunAsUser 返回当前 Worker 是否具备跨会话用户令牌切换能力（仅 LocalSystem 可靠支持）
func CanRunAsUser() bool {
	isSystem, _, _, err := isCurrentProcessLocalSystem()
	return err == nil && isSystem
}

func isCurrentProcessLocalSystem() (isSystem bool, domain, user string, err error) {
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return false, "", "", fmt.Errorf("OpenProcessToken failed: %w", err)
	}
	defer tok.Close()

	tu, err := tok.GetTokenUser()
	if err != nil {
		return false, "", "", fmt.Errorf("GetTokenUser failed: %w", err)
	}
	sysSID, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return false, "", "", fmt.Errorf("CreateWellKnownSid(LocalSystem) failed: %w", err)
	}
	if windows.EqualSid(tu.User.Sid, sysSID) {
		return true, "", "SYSTEM", nil
	}
	account, dom, _, err := tu.User.Sid.LookupAccount("")
	if err != nil {
		return false, "", "", fmt.Errorf("LookupAccount failed: %w", err)
	}
	return false, dom, account, nil
}

func queryWTSSessionString(sessionID uint32, infoClass uint32) string {
	var buf *uint16
	var bytesReturned uint32
	ret, _, _ := procWTSQuerySessionInformation.Call(
		wtsCurrentServerHandle,
		uintptr(sessionID),
		uintptr(infoClass),
		uintptr(unsafe.Pointer(&buf)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if ret == 0 || buf == nil {
		return ""
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(buf)))
	return windows.UTF16PtrToString(buf)
}

func enumerateUserSessions() ([]userSession, error) {
	var raw *windows.WTS_SESSION_INFO
	var count uint32
	if err := windows.WTSEnumerateSessions(wtsCurrentServerHandle, 0, 1, &raw, &count); err != nil {
		return nil, fmt.Errorf("WTSEnumerateSessions failed: %w", err)
	}
	if raw == nil || count == 0 {
		return nil, nil
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(raw)))

	entries := unsafe.Slice(raw, count)
	sessions := make([]userSession, 0, count)
	for _, e := range entries {
		user := strings.TrimSpace(queryWTSSessionString(e.SessionID, wtsUserNameInfoClass))
		if user == "" {
			continue
		}
		domain := strings.TrimSpace(queryWTSSessionString(e.SessionID, wtsDomainNameInfoClass))
		sessions = append(sessions, userSession{
			SessionID: e.SessionID,
			Domain:    domain,
			User:      user,
			State:     e.State,
		})
	}
	return sessions, nil
}

func encodeEnvBlock(env []string) ([]uint16, error) {
	var block []uint16
	for _, entry := range env {
		if entry == "" || strings.ContainsRune(entry, 0) {
			continue
		}
		u16, err := windows.UTF16FromString(entry)
		if err != nil {
			return nil, err
		}
		block = append(block, u16...)
	}
	// Windows 环境变量块要求以双 NUL (\0\0) 结尾
	block = append(block, 0)
	if len(block) == 1 {
		block = append(block, 0)
	}
	return block, nil
}

// resolveUserLaunch 判定 req.User 应走本进程直启还是 CreateProcessAsUser 切换至目标已登录用户令牌。
// 返回 primaryToken != 0 时，调用方负责关闭 primaryToken。
func resolveUserLaunch(targetUser string) (primaryToken windows.Token, resolvedUser string, err error) {
	if targetUser != "" && strings.TrimSpace(targetUser) == "" {
		return 0, "", errors.New("user cannot be empty or whitespace-only (omit user for SYSTEM, use '*' for active session, or specify a username)")
	}
	targetUser = strings.TrimSpace(targetUser)
	if targetUser == "" {
		return 0, "", nil
	}

	isSystem, curDomain, curUser, err := isCurrentProcessLocalSystem()
	if err != nil {
		return 0, "", err
	}
	if !isSystem {
		// 非 SYSTEM 模式下拒绝 "*" 通配（防提权管理员/专用服务账号被远程 MCP 误当作受限登录用户），仅允许显式匹配自身用户名
		if targetUser == protocol.ActiveUserSession {
			return 0, "", fmt.Errorf("cannot resolve active user session with '*': worker is running as %s (not LocalSystem); specify explicit username or run worker as LocalSystem service", curUser)
		}
		if !matchCurrentUser(targetUser, curUser, curDomain) {
			return 0, "", fmt.Errorf("cannot switch to user %q: worker is running as %s (not LocalSystem)", targetUser, curUser)
		}
		display := curUser
		if curDomain != "" {
			display = curDomain + `\` + curUser
		}
		return 0, display, nil
	}

	sessions, err := enumerateUserSessions()
	if err != nil {
		return 0, "", err
	}
	sess, err := findTargetSession(targetUser, sessions)
	if err != nil {
		return 0, "", err
	}

	var sessionToken windows.Token
	if err := windows.WTSQueryUserToken(sess.SessionID, &sessionToken); err != nil {
		return 0, "", fmt.Errorf("WTSQueryUserToken(session %d, user %s) failed: %w", sess.SessionID, sess.displayName(), err)
	}
	defer sessionToken.Close()

	const desiredAccess = windows.TOKEN_ASSIGN_PRIMARY |
		windows.TOKEN_DUPLICATE |
		windows.TOKEN_QUERY |
		windows.TOKEN_ADJUST_DEFAULT |
		windows.TOKEN_ADJUST_SESSIONID

	var duplicated windows.Token
	if err := windows.DuplicateTokenEx(
		sessionToken,
		desiredAccess,
		nil,
		windows.SecurityImpersonation,
		windows.TokenPrimary,
		&duplicated,
	); err != nil {
		return 0, "", fmt.Errorf("DuplicateTokenEx failed: %w", err)
	}
	return duplicated, sess.displayName(), nil
}

// startProcessAsUser 以目标用户 Primary Token 创建无窗受管进程：
// - 使用 PROC_THREAD_ATTRIBUTE_HANDLE_LIST 仅继承 NUL stdin 与 stdout/stderr 管道写端，严防泄漏 Worker/SYSTEM 句柄；
// - 使用 CREATE_SUSPENDED 先绑定 Win32 Job Object 再恢复执行，彻底消除子进程逃逸竞态；
// - 使用 inheritExisting=false 的用户独立环境块（带 User PATH、%USERPROFILE%），不泄漏 SYSTEM 环境变量。
func startProcessAsUser(token windows.Token, spec shellSpec, reqDir string, jobObj *JobObject, multiWriter io.Writer) (*userProcess, string, error) {
	// 1. 构建用户独立环境块（不包含 SYSTEM 环境变量）
	envSlice, err := token.Environ(false)
	if err != nil {
		return nil, "", fmt.Errorf("load user environment block failed: %w", err)
	}
	envBlock, err := encodeEnvBlock(envSlice)
	if err != nil {
		return nil, "", fmt.Errorf("encode user environment block failed: %w", err)
	}

	// 2. 工作目录：未显式指定时默认落在目标用户 Profile 目录，避免标准用户在 System32 写入失败
	dir := strings.TrimSpace(reqDir)
	if dir == "" {
		profileDir, pErr := token.GetUserProfileDirectory()
		if pErr != nil {
			return nil, "", fmt.Errorf("resolve user profile directory failed (specify --dir explicitly): %w", pErr)
		}
		profileDir = strings.TrimSpace(profileDir)
		if profileDir == "" {
			return nil, "", errors.New("resolved user profile directory is empty (specify --dir explicitly)")
		}
		dir = profileDir
	}

	// 3. 创建非继承管道，仅把写端与 NUL 输入句柄加入 PROC_THREAD_ATTRIBUTE_HANDLE_LIST 白名单
	var stdoutR, stdoutW windows.Handle
	if err := windows.CreatePipe(&stdoutR, &stdoutW, &windows.SecurityAttributes{
		Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
	}, 0); err != nil {
		return nil, "", fmt.Errorf("CreatePipe failed: %w", err)
	}
	cleanupR := true
	cleanupW := true
	defer func() {
		if cleanupR && stdoutR != 0 {
			_ = windows.CloseHandle(stdoutR)
		}
		if cleanupW && stdoutW != 0 {
			_ = windows.CloseHandle(stdoutW)
		}
	}()

	if err := windows.SetHandleInformation(stdoutW, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		return nil, "", fmt.Errorf("SetHandleInformation(stdoutW) failed: %w", err)
	}

	nulPtr, err := windows.UTF16PtrFromString("NUL")
	if err != nil {
		return nil, "", err
	}
	nulIn, err := windows.CreateFile(
		nulPtr,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		&windows.SecurityAttributes{
			Length:        uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
			InheritHandle: 1,
		},
		windows.OPEN_EXISTING,
		0,
		0,
	)
	if err != nil {
		return nil, "", fmt.Errorf("open NUL stdin failed: %w", err)
	}
	cleanupNul := true
	defer func() {
		if cleanupNul && nulIn != 0 {
			_ = windows.CloseHandle(nulIn)
		}
	}()

	attrList, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return nil, "", fmt.Errorf("NewProcThreadAttributeList failed: %w", err)
	}
	defer attrList.Delete()

	inheritedHandles := []windows.Handle{nulIn, stdoutW}
	if err := attrList.Update(
		windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
		unsafe.Pointer(&inheritedHandles[0]),
		uintptr(len(inheritedHandles))*unsafe.Sizeof(inheritedHandles[0]),
	); err != nil {
		return nil, "", fmt.Errorf("UpdateProcThreadAttribute(HANDLE_LIST) failed: %w", err)
	}

	// 4. 构造 StartupInfoEx（显式指定 winsta0\default 避免 Session 0 -> Session 1+ 加载 user32.dll 报错 0xC0000142）
	desktopPtr, err := windows.UTF16PtrFromString(`winsta0\default`)
	if err != nil {
		return nil, "", err
	}
	appPtr, err := windows.UTF16PtrFromString(spec.appPath)
	if err != nil {
		return nil, "", err
	}
	cmdLinePtr, err := windows.UTF16PtrFromString(spec.cmdLine)
	if err != nil {
		return nil, "", err
	}
	var dirPtr *uint16
	if dir != "" {
		dirPtr, err = windows.UTF16PtrFromString(dir)
		if err != nil {
			return nil, "", err
		}
	}

	var siEx windows.StartupInfoEx
	siEx.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.Desktop = desktopPtr
	siEx.Flags = windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW
	siEx.ShowWindow = windows.SW_HIDE
	siEx.StdInput = nulIn
	siEx.StdOutput = stdoutW
	siEx.StdErr = stdoutW
	siEx.ProcThreadAttributeList = attrList.List()

	var pi windows.ProcessInformation
	const creationFlags = windows.CREATE_SUSPENDED |
		windows.CREATE_NO_WINDOW |
		windows.CREATE_UNICODE_ENVIRONMENT |
		windows.EXTENDED_STARTUPINFO_PRESENT

	err = windows.CreateProcessAsUser(
		token,
		appPtr,
		cmdLinePtr,
		nil,
		nil,
		true,
		creationFlags,
		&envBlock[0],
		dirPtr,
		&siEx.StartupInfo,
		&pi,
	)
	runtime.KeepAlive(inheritedHandles)
	runtime.KeepAlive(attrList)
	runtime.KeepAlive(envBlock)
	if err != nil {
		return nil, "", fmt.Errorf("CreateProcessAsUser failed: %w", err)
	}

	// 5. 在进程恢复前绑定 Win32 Job Object，杜绝子孙进程脱离托管
	if err := jobObj.AssignProcess(pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		return nil, "", fmt.Errorf("assign user process to job object failed: %w", err)
	}

	// 关闭父进程持有的子端写句柄与 NUL 句柄，确保子进程退出时管道立即到达 EOF
	_ = windows.CloseHandle(stdoutW)
	cleanupW = false
	_ = windows.CloseHandle(nulIn)
	cleanupNul = false

	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = jobObj.Terminate(1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		return nil, "", fmt.Errorf("ResumeThread failed: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)

	// 启动异步日志排水 goroutine（所有权移交 stdoutRFile）
	stdoutRFile := os.NewFile(uintptr(stdoutR), "job-stdout")
	cleanupR = false
	pipeDone := make(chan struct{})
	go func() {
		defer close(pipeDone)
		defer stdoutRFile.Close()
		_, _ = io.Copy(multiWriter, stdoutRFile)
	}()

	return &userProcess{
		pid:      int(pi.ProcessId),
		hProcess: pi.Process,
		pipeDone: pipeDone,
	}, dir, nil
}

// buildCommandLine 遵循 Windows 标准参数转义规则拼接完整命令行（用于 CreateProcessAsUser）
func buildCommandLine(args []string) string {
	escaped := make([]string, len(args))
	for i, arg := range args {
		escaped[i] = syscall.EscapeArg(arg)
	}
	return strings.Join(escaped, " ")
}
