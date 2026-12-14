package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

const (
	stderrMaxLines      = 20
	stderrMaxLineBytes  = 256 * 1024
	stderrMaxCleanChars = 4096
)

// UpdateHandler 对齐 ACPConnection 的 session/update 回调
type UpdateHandler func(ctx context.Context, params map[string]any)

// ServerRequestHandler 处理外部 Agent 发起的请求；handled=false 时回退内置默认响应
type ServerRequestHandler func(ctx context.Context, method string, params map[string]any) (map[string]any, bool)

// ServerRequestHooks 在 readLoop 内同步捕获写入守卫与投递失败回调
type ServerRequestHooks struct {
	WriteGuard      func(params map[string]any) func(result map[string]any) bool
	DeliveryFailure func(params map[string]any) func(reason string)
}

// RequestError 对端返回 JSON-RPC error
type RequestError struct {
	Body        map[string]any
	AuthMethods []map[string]any
}

func (e *RequestError) Error() string {
	if e == nil {
		return "ACP: 未知错误"
	}
	return formatACPError(e.Body, e.AuthMethods)
}

// Code 返回 JSON-RPC 错误码
func (e *RequestError) Code() int {
	if e == nil || e.Body == nil {
		return 0
	}
	return intFromJSON(e.Body["code"])
}

func formatACPError(body map[string]any, authMethods []map[string]any) string {
	if body == nil {
		return "ACP 请求失败"
	}
	code := intFromJSON(body["code"])
	message := strings.TrimSpace(stringValue(body["message"]))
	if code == -32000 {
		parts := []string{"外部 Agent 需要先完成身份认证"}
		if message != "" {
			parts = append(parts, message)
		}
		if data, ok := body["data"].(map[string]any); ok {
			for _, key := range []string{"hint", "details", "description"} {
				if val := strings.TrimSpace(stringValue(data[key])); val != "" {
					parts = append(parts, val)
				}
			}
		}
		if len(authMethods) > 0 {
			methods := make([]string, 0, len(authMethods))
			for _, m := range authMethods {
				label := strings.TrimSpace(stringValue(m["name"]))
				if label == "" {
					label = strings.TrimSpace(stringValue(m["id"]))
				}
				if label == "" {
					continue
				}
				if vars, ok := m["vars"].([]any); ok && len(vars) > 0 {
					varNames := make([]string, 0, len(vars))
					for _, raw := range vars {
						if vm, ok := raw.(map[string]any); ok {
							if n := strings.TrimSpace(stringValue(vm["name"])); n != "" {
								varNames = append(varNames, n)
							}
						} else if s := strings.TrimSpace(stringValue(raw)); s != "" {
							varNames = append(varNames, s)
						}
					}
					if len(varNames) > 0 {
						label += "（环境变量：" + strings.Join(varNames, ", ") + "）"
					}
				}
				methods = append(methods, label)
			}
			if len(methods) > 0 {
				parts = append(parts, "可用认证方式："+strings.Join(methods, " / "))
			}
		}
		return strings.Join(parts, "；")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "ACP: " + fmt.Sprint(body)
	}
	return "ACP: " + string(raw)
}

type pendingReply struct {
	ch         chan replyResult
	onResponse func(wireSeq int64, result any)
}

type replyResult struct {
	result  any
	wireSeq int64
	err     error
}

// Bridge 对齐 acp.ACPConnection：NDJSON stdio 或 TCP
type Bridge struct {
	onUpdate        UpdateHandler
	onServerRequest ServerRequestHandler
	requestHooks    ServerRequestHooks

	mu       sync.Mutex
	writeMu  sync.Mutex
	running  bool
	failure  error
	sequence int
	pending  map[int]pendingReply

	inboundSeq      atomic.Int64
	activeUpdateSeq atomic.Int64
	authMethods     []map[string]any

	stdin  io.WriteCloser
	stdout io.ReadCloser
	reader *bufio.Reader
	cmd    *exec.Cmd
	conn   io.Closer

	stderrLines []string

	readCancel context.CancelFunc
	readDone   chan struct{}
	recvCh     chan map[string]any
}

// NewBridge 创建未连接的桥
func NewBridge() *Bridge {
	return &Bridge{
		pending: make(map[int]pendingReply),
		recvCh:  make(chan map[string]any, 8),
	}
}

// SetUpdateHandler 注册 session/update 回调
func (b *Bridge) SetUpdateHandler(h UpdateHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onUpdate = h
}

// SetServerRequestHandler 注册外部 Agent 请求处理器（权限审批等）
func (b *Bridge) SetServerRequestHandler(h ServerRequestHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onServerRequest = h
}

// SetServerRequestHooks 注册 readLoop 内同步捕获的权限写守卫与投递失败处理
func (b *Bridge) SetServerRequestHooks(hooks ServerRequestHooks) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requestHooks = hooks
}

// ActiveUpdateSeq 返回当前正在处理的 session/update 的入站接收序号
func (b *Bridge) ActiveUpdateSeq() int64 {
	return b.activeUpdateSeq.Load()
}

// AuthMethods 返回 initialize 协商得到的认证方式列表
func (b *Bridge) AuthMethods() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	return cloneMapSlice(b.authMethods)
}

// Connected 读写泵仍在运行且未记录致命失败
func (b *Bridge) Connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running && b.failure == nil
}

// Failure 返回读循环记录的致命错误
func (b *Bridge) Failure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failure
}

// Start 在 DialStdio/DialTCP 之后显式启动读循环；Dial* 已自动 Start
func (b *Bridge) Start() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return nil
	}
	if b.stdout == nil {
		return ErrNotConnected
	}
	b.startReadLocked()
	return nil
}

// Stop 关闭连接并等待子进程退出；若无法确认进程退出则返回错误
func (b *Bridge) Stop(ctx context.Context, timeoutSec float64) error {
	b.mu.Lock()
	if !b.running && b.stdin == nil && b.cmd == nil && b.conn == nil {
		b.mu.Unlock()
		return nil
	}
	stdin := b.stdin
	stdout := b.stdout
	cmd := b.cmd
	conn := b.conn
	readCancel := b.readCancel
	readDone := b.readDone
	b.stdin = nil
	b.stdout = nil
	b.reader = nil
	b.cmd = nil
	b.conn = nil
	b.running = false
	b.readCancel = nil
	b.readDone = nil
	b.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	} else {
		if stdin != nil {
			_ = stdin.Close()
		}
		if stdout != nil {
			_ = stdout.Close()
		}
	}
	if readCancel != nil {
		readCancel()
	}
	if readDone != nil {
		<-readDone
	}

	if ctx == nil {
		ctx = context.Background()
	}
	waitCtx := ctx
	if timeoutSec > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
		defer cancel()
	}

	var exitErr error
	if cmd != nil && cmd.Process != nil {
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
			// 子进程已退出，清理残留子进程组
			_ = killBridgeProcessTree(cmd.Process.Pid)
		case <-waitCtx.Done():
			_ = killBridgeProcessTree(cmd.Process.Pid)
			_ = cmd.Process.Kill()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				exitErr = fmt.Errorf("ACP 子进程退出未确认（pid=%d）", cmd.Process.Pid)
			}
		}
	}
	b.mu.Lock()
	b.failPendingLocked(errors.New("ACP 连接已关闭"))
	b.mu.Unlock()
	return exitErr
}

// Send 写入一条 JSON-RPC 帧
func (b *Bridge) Send(ctx context.Context, message map[string]any) error {
	return b.SendWithGuard(ctx, message, 0, nil)
}

// SendWithGuard 在写锁内执行 beforeWrite 守卫并支持写入超时
func (b *Bridge) SendWithGuard(ctx context.Context, message map[string]any, timeout time.Duration, beforeWrite func() bool) error {
	b.mu.Lock()
	fail := b.failure
	stdin := b.stdin
	b.mu.Unlock()
	if fail != nil {
		return fail
	}
	if stdin == nil {
		return ErrNotConnected
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}

	b.writeMu.Lock()
	defer b.writeMu.Unlock()

	if beforeWrite != nil && !beforeWrite() {
		return nil
	}
	b.mu.Lock()
	fail = b.failure
	stdin = b.stdin
	b.mu.Unlock()
	if fail != nil {
		return fail
	}
	if stdin == nil {
		return ErrNotConnected
	}

	if timeout <= 0 {
		return WriteFrame(stdin, message)
	}
	done := make(chan error, 1)
	go func() {
		done <- WriteFrame(stdin, message)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		err := &WriteTimeoutError{Message: fmt.Sprintf("ACP 写入超时（%v）", timeout)}
		b.mu.Lock()
		if b.failure == nil {
			b.failure = err
			b.failPendingLocked(err)
		}
		b.mu.Unlock()
		return err
	}
}

// Receive 等待读循环投递的非响应帧（通知或未识别的消息），带 ctx 超时
func (b *Bridge) Receive(ctx context.Context) (map[string]any, error) {
	select {
	case msg := <-b.recvCh:
		return msg, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Request 对齐 request(method, params, timeout)
func (b *Bridge) Request(ctx context.Context, method string, params map[string]any, timeoutSec float64) (any, error) {
	result, _, err := b.RequestWithSeq(ctx, method, params, timeoutSec, nil)
	return result, err
}

// RequestWithSeq 发送请求并返回响应帧的入站接收序号；onResponse 在 readLoop 内同步触发
func (b *Bridge) RequestWithSeq(ctx context.Context, method string, params map[string]any, timeoutSec float64, onResponse func(wireSeq int64, result any)) (any, int64, error) {
	b.mu.Lock()
	if b.failure != nil {
		err := b.failure
		b.mu.Unlock()
		return nil, 0, err
	}
	b.sequence++
	id := b.sequence
	ch := make(chan replyResult, 1)
	b.pending[id] = pendingReply{ch: ch, onResponse: onResponse}
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}()

	if params == nil {
		params = map[string]any{}
	}
	writeTimeout := time.Duration(0)
	if timeoutSec > 0 {
		writeTimeout = time.Duration(timeoutSec * float64(time.Second))
	}
	if err := b.SendWithGuard(ctx, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}, writeTimeout, nil); err != nil {
		return nil, 0, err
	}

	waitCtx := ctx
	if timeoutSec > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, time.Duration(timeoutSec*float64(time.Second)))
		defer cancel()
	}

	select {
	case rep := <-ch:
		if rep.err != nil {
			return nil, rep.wireSeq, rep.err
		}
		return rep.result, rep.wireSeq, nil
	case <-waitCtx.Done():
		if errors.Is(waitCtx.Err(), context.Canceled) && ctx != nil && ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		details := b.StderrTail()
		if details != "" {
			return nil, 0, fmt.Errorf("ACP %s 超时（%.g 秒），请求未重试\n外部进程 stderr：\n%s", method, timeoutSec, details)
		}
		return nil, 0, fmt.Errorf("ACP %s 超时（%.g 秒），请求未重试", method, timeoutSec)
	}
}

// Notify 发送 JSON-RPC 通知
func (b *Bridge) Notify(ctx context.Context, method string, params map[string]any) error {
	if params == nil {
		params = map[string]any{}
	}
	return b.Send(ctx, map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
}

// Initialize 对齐 initialize 握手；允许不含 HTTP MCP 的本机 Agent 通过 stdio 桥接挂载
func (b *Bridge) Initialize(ctx context.Context, cfg Config, cwd string, clientName string, mcpPort *int) (map[string]any, error) {
	if !b.Connected() {
		if err := b.dialFromConfig(ctx, cfg, cwd, mcpPort); err != nil {
			return nil, err
		}
	}
	raw, err := b.Request(ctx, "initialize", map[string]any{
		"protocolVersion": 1,
		"clientInfo":      map[string]any{"name": clientName, "version": "1"},
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
			"plan":     map[string]any{},
			"session": map[string]any{
				"configOptions": map[string]any{
					"boolean": map[string]any{},
				},
			},
		},
	}, cfg.ACPTimeoutSec)
	if err != nil {
		return nil, err
	}
	initialized, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("ACP initialize 返回类型无效")
	}
	if pv, _ := initialized["protocolVersion"].(float64); int(pv) != 1 {
		return nil, fmt.Errorf("外部 Agent 未协商 ACP v1")
	}
	if rawAuth, ok := initialized["authMethods"].([]any); ok {
		b.mu.Lock()
		b.authMethods = mapSliceFromAny(rawAuth)
		b.mu.Unlock()
	}
	capabilities, _ := initialized["agentCapabilities"].(map[string]any)
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	return capabilities, nil
}

// OpenSession 对齐 session/new 或 session/resume
func (b *Bridge) OpenSession(ctx context.Context, cwd string, mount map[string]any, sessionID string, timeoutSec float64) (map[string]any, error) {
	return b.OpenSessionWithMethod(ctx, cwd, mount, sessionID, "", timeoutSec)
}

// OpenSessionWithMethod 按指定 resumeMethod 打开会话；空 sessionID 时使用 session/new
func (b *Bridge) OpenSessionWithMethod(ctx context.Context, cwd string, mount map[string]any, sessionID, resumeMethod string, timeoutSec float64) (map[string]any, error) {
	out, _, err := b.OpenSessionWithMethodAndSeq(ctx, cwd, mount, sessionID, resumeMethod, timeoutSec, nil)
	return out, err
}

// OpenSessionWithMethodAndSeq 打开会话并返回响应入站序号
func (b *Bridge) OpenSessionWithMethodAndSeq(ctx context.Context, cwd string, mount map[string]any, sessionID, resumeMethod string, timeoutSec float64, onResponse func(wireSeq int64, result any)) (map[string]any, int64, error) {
	method := "session/new"
	params := map[string]any{"cwd": cwd, "mcpServers": []any{mount}}
	if sessionID != "" {
		method = "session/resume"
		if resumeMethod == "load" {
			method = "session/load"
		}
		params["sessionId"] = sessionID
	}
	raw, seq, err := b.RequestWithSeq(ctx, method, params, timeoutSec, onResponse)
	if err != nil {
		return nil, seq, err
	}
	out, ok := raw.(map[string]any)
	if !ok {
		return nil, seq, fmt.Errorf("ACP %s 返回类型无效", method)
	}
	return out, seq, nil
}

// Close 委托 Stop
func (b *Bridge) Close(ctx context.Context) error {
	return b.Stop(ctx, 0)
}

// StderrTail 最近 stderr 行，已脱敏
func (b *Bridge) StderrTail() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.stderrLines) == 0 {
		return ""
	}
	return stringsJoinLines(b.stderrLines)
}

func (b *Bridge) startReadLocked() {
	if b.running {
		return
	}
	readCtx, cancel := context.WithCancel(context.Background())
	b.readCancel = cancel
	b.readDone = make(chan struct{})
	b.running = true
	reader := b.reader
	if reader == nil {
		reader = bufio.NewReader(b.stdout)
	}
	go b.readLoop(readCtx, reader)
}

func (b *Bridge) readLoop(ctx context.Context, reader *bufio.Reader) {
	defer close(b.readDone)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		message, err := ReadFrame(reader)
		if err != nil {
			b.mu.Lock()
			if b.failure == nil {
				if errors.Is(err, io.EOF) {
					tail := stringsJoinLines(b.stderrLines)
					if tail != "" {
						b.failure = fmt.Errorf("ACP 连接已关闭\n%s", tail)
					} else {
						b.failure = fmt.Errorf("ACP 连接已关闭")
					}
				} else {
					b.failure = err
				}
				b.failPendingLocked(b.failure)
			}
			b.mu.Unlock()
			return
		}
		b.dispatch(ctx, message)
	}
}

func (b *Bridge) dispatch(ctx context.Context, message map[string]any) {
	wireSeq := b.inboundSeq.Add(1)
	if method, ok := message["method"].(string); ok {
		if id, hasID := message["id"]; hasID {
			b.handleServerRequest(ctx, message, method, id)
			return
		}
		if method == "session/update" {
			params, _ := message["params"].(map[string]any)
			b.mu.Lock()
			h := b.onUpdate
			b.mu.Unlock()
			if h != nil {
				b.activeUpdateSeq.Store(wireSeq)
				h(ctx, params)
				b.activeUpdateSeq.Store(0)
			}
			return
		}
		b.tryRecv(message)
		return
	}
	if idRaw, ok := message["id"]; ok {
		id := intFromJSON(idRaw)
		b.mu.Lock()
		p, ok := b.pending[id]
		authMethods := cloneMapSlice(b.authMethods)
		b.mu.Unlock()
		if !ok {
			b.tryRecv(message)
			return
		}
		if errObj, ok := message["error"]; ok {
			errMap, _ := errObj.(map[string]any)
			p.ch <- replyResult{wireSeq: wireSeq, err: &RequestError{Body: errMap, AuthMethods: authMethods}}
			return
		}
		if p.onResponse != nil {
			p.onResponse(wireSeq, message["result"])
		}
		p.ch <- replyResult{wireSeq: wireSeq, result: message["result"]}
	}
}

func (b *Bridge) handleServerRequest(ctx context.Context, message map[string]any, method string, id any) {
	b.mu.Lock()
	handler := b.onServerRequest
	hooks := b.requestHooks
	b.mu.Unlock()
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	params, _ := message["params"].(map[string]any)
	if handler != nil {
		var writeGuard func(map[string]any) bool
		var onDeliveryFailure func(string)
		if method == "session/request_permission" {
			if hooks.WriteGuard != nil {
				writeGuard = hooks.WriteGuard(params)
			}
			if hooks.DeliveryFailure != nil {
				onDeliveryFailure = hooks.DeliveryFailure(params)
			}
		}
		go func() {
			reply, handled := handler(ctx, method, params)
			if !handled {
				b.sendDefaultServerResponse(ctx, resp, method, params)
				return
			}
			if reply == nil {
				reply = map[string]any{}
			}
			resp["result"] = reply
			var guard func() bool
			if writeGuard != nil {
				guard = func() bool { return writeGuard(reply) }
			}
			sendTimeout := 10 * time.Second
			if err := b.SendWithGuard(ctx, resp, sendTimeout, guard); err != nil {
				if onDeliveryFailure != nil {
					onDeliveryFailure(err.Error())
				}
			}
		}()
		return
	}
	b.sendDefaultServerResponse(ctx, resp, method, params)
}

func (b *Bridge) sendDefaultServerResponse(ctx context.Context, resp map[string]any, method string, params map[string]any) {
	switch method {
	case "session/request_permission":
		options, _ := params["options"].([]any)
		var optionID string
		for _, opt := range options {
			m, _ := opt.(map[string]any)
			if m["kind"] == "allow_once" {
				optionID, _ = m["optionId"].(string)
				break
			}
		}
		if optionID != "" {
			resp["result"] = map[string]any{
				"outcome": map[string]any{"outcome": "selected", "optionId": optionID},
			}
		} else {
			resp["result"] = map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		}
	default:
		resp["error"] = map[string]any{
			"code":    -32601,
			"message": "客户端未提供此能力：" + method,
		}
	}
	_ = b.Send(ctx, resp)
}

func (b *Bridge) tryRecv(message map[string]any) {
	select {
	case b.recvCh <- message:
	default:
	}
}

func (b *Bridge) failPendingLocked(err error) {
	for id, p := range b.pending {
		select {
		case p.ch <- replyResult{err: err}:
		default:
		}
		delete(b.pending, id)
	}
}

func (b *Bridge) appendStderr(line string) {
	b.stderrLines = append(b.stderrLines, line)
	if len(b.stderrLines) > stderrMaxLines {
		b.stderrLines = b.stderrLines[len(b.stderrLines)-stderrMaxLines:]
	}
}

func (b *Bridge) dialFromConfig(ctx context.Context, cfg Config, cwd string, mcpPort *int) error {
	switch cfg.Connection {
	case ConnectionDSHDesktop:
		info, err := LoadDesktopBridgeInfo(DesktopManifestPath(cfg))
		if err != nil {
			return err
		}
		addr := fmt.Sprintf("%s:%d", info.Host, info.Port)
		return b.DialTCP(ctx, addr, info.Token, cfg.ACPTimeoutSec)
	default:
		args := cfg.ACPArgs
		if cfg.Connection == ConnectionDSH {
			args = []string{"--profile", "acp"}
		}
		needsPort := false
		for _, arg := range args {
			if strings.Contains(arg, "{mcp_port}") {
				needsPort = true
				break
			}
		}
		if needsPort {
			if mcpPort == nil {
				return fmt.Errorf("ACP 启动参数使用了 {mcp_port}，但工具服务尚未启动")
			}
			replaced := make([]string, len(args))
			portStr := fmt.Sprintf("%d", *mcpPort)
			for i, arg := range args {
				replaced[i] = strings.ReplaceAll(arg, "{mcp_port}", portStr)
			}
			args = replaced
		}
		return b.DialStdio(ctx, cfg.ACPCommand, args, cwd, cfg.ACPEnv)
	}
}

func intFromJSON(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	default:
		return 0
	}
}

func stringsJoinLines(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n")
}

var (
	stderrAuthHeaderRe    = regexp.MustCompile(`(?i)\b(Authorization|Proxy-Authorization)\s*[:=]\s*(?:(?:Bearer|Basic|Digest|OAuth|AWS4-HMAC-SHA256|SCRAM-SHA-\d+)\s+)?[^\s"',;\}\]]+`)
	stderrAPIKeyHeaderRe  = regexp.MustCompile(`(?i)\b(x-api-key|api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|client[_-]?secret|session[_-]?token|auth[_-]?token|secret|password|passwd|token)\s*[:=]\s*["']?[^\s"',;\}\]]+["']?`)
	stderrSecretTokenRe   = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{12,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|xox[baprs]-[A-Za-z0-9-]{10,}|AIza[0-9A-Za-z_-]{20,}|AKIA[0-9A-Z]{16})\b`)
	stderrURLCredsRe      = regexp.MustCompile(`(?i)(https?://)([^/\s:@]+:[^/\s@]+@)`)
	stderrSensitiveQSRe   = regexp.MustCompile(`(?i)([?&](?:token|access_token|refresh_token|api_key|apikey|key|secret|password|code|signature|sig|auth)=)([^&#\s]+)`)
	stderrPairURLRe       = regexp.MustCompile(`(?i)https?://[^\s]*?/pair#[^\s"']+`)
	stderrGoogleAuthURLRe = regexp.MustCompile(`(?i)https?://accounts\.google\.com/[^\s"']+`)
)

// sanitizeACPStrerr 对外部 ACP 子进程 stderr 行脱敏并截断，避免密钥、令牌或用户目录泄露到日志与错误提示
func sanitizeACPStrerr(line string) string {
	cleaned := strings.TrimRight(line, "\r\n")
	if cleaned == "" {
		return ""
	}
	cleaned = stderrPairURLRe.ReplaceAllString(cleaned, "[redacted-pair-url]")
	cleaned = stderrGoogleAuthURLRe.ReplaceAllString(cleaned, "[redacted-auth-url]")
	cleaned = stderrURLCredsRe.ReplaceAllString(cleaned, "$1[redacted]@")
	cleaned = stderrSensitiveQSRe.ReplaceAllString(cleaned, "$1[redacted]")
	cleaned = stderrAuthHeaderRe.ReplaceAllString(cleaned, "$1: [redacted]")
	cleaned = stderrAPIKeyHeaderRe.ReplaceAllString(cleaned, "$1=[redacted]")
	cleaned = stderrSecretTokenRe.ReplaceAllString(cleaned, "[redacted-secret]")

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleaned = strings.ReplaceAll(cleaned, home, "~")
	}
	if userProfile := os.Getenv("USERPROFILE"); userProfile != "" {
		cleaned = strings.ReplaceAll(cleaned, userProfile, "~")
	}
	return truncateRunes(cleaned, stderrMaxCleanChars)
}

// drainBridgeStderr 按块读取 stderr，丢弃超长行而不中断读取循环，所有行先脱敏再记录
func drainBridgeStderr(r io.Reader, appendLine func(string)) {
	reader := bufio.NewReaderSize(r, 16*1024)
	var buf bytes.Buffer
	oversized := false
	emit := func() {
		if oversized {
			const msg = "[redacted stderr line: oversized line discarded]"
			appendLine(msg)
			zap.L().Warn("ACP stderr", zap.String("line", msg))
			buf.Reset()
			oversized = false
			return
		}
		if buf.Len() == 0 {
			return
		}
		sanitized := sanitizeACPStrerr(buf.String())
		buf.Reset()
		if sanitized == "" {
			return
		}
		appendLine(sanitized)
		zap.L().Warn("ACP stderr", zap.String("line", sanitized))
	}
	for {
		chunk, isPrefix, err := reader.ReadLine()
		if len(chunk) > 0 {
			if !oversized {
				if buf.Len()+len(chunk) > stderrMaxLineBytes {
					oversized = true
					buf.Reset()
				} else {
					_, _ = buf.Write(chunk)
				}
			}
		}
		if !isPrefix && (len(chunk) > 0 || oversized || err == nil) {
			emit()
		}
		if err != nil {
			emit()
			return
		}
	}
}
