package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// MCPStdioBridgeFlag 启动独立 stdio ↔ Streamable HTTP MCP 桥接子进程的 CLI 标记
	MCPStdioBridgeFlag = "--mcp-stdio-bridge"

	envMCPBridgeURL     = "MAIBOT_MCP_BRIDGE_URL"
	envMCPBridgeToken   = "MAIBOT_MCP_BRIDGE_TOKEN"
	envMCPBridgeTimeout = "MAIBOT_MCP_BRIDGE_TIMEOUT"

	mcpBridgeMaxWorkers      = 8
	mcpBridgeQueueMultiplier = 4
)

// parseSSEPayloads 从 text/event-stream 响应体提取所有非空 JSON-RPC data 载荷
func parseSSEPayloads(body []byte) [][]byte {
	var payloads [][]byte
	var eventLines []string
	flush := func() {
		if len(eventLines) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(eventLines, "\n"))
		eventLines = eventLines[:0]
		if joined != "" {
			payloads = append(payloads, []byte(joined))
		}
	}
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			eventLines = append(eventLines, strings.TrimLeft(line[5:], " "))
		}
	}
	flush()
	return payloads
}

func makeMCPBridgeJSONRPCError(requestID any, message string, code int) []byte {
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func newMCPBridgeHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// 直连本机回环，禁止环境变量或系统代理劫持 127.0.0.1
	transport.Proxy = nil
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}
}

func forwardMCPJSONRPCMessage(client *http.Client, rawLine []byte, url, token string) [][]byte {
	stripped := bytes.TrimSpace(rawLine)
	if len(stripped) == 0 {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(stripped, &parsed); err != nil {
		return [][]byte{makeMCPBridgeJSONRPCError(nil, fmt.Sprintf("无效的 JSON-RPC 请求：%v", err), -32700)}
	}
	requestID, hasIDKey := parsed["id"]
	hasID := hasIDKey && requestID != nil

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(stripped))
	if err != nil {
		if !hasID {
			return nil
		}
		return [][]byte{makeMCPBridgeJSONRPCError(requestID, fmt.Sprintf("MCP HTTP 桥接请求构造失败：%v", err), -32000)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		if !hasID {
			return nil
		}
		return [][]byte{makeMCPBridgeJSONRPCError(requestID, fmt.Sprintf("MCP HTTP 桥接请求失败：%v", err), -32000)}
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		if !hasID {
			return nil
		}
		detail := strings.TrimSpace(string(body))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		summary := fmt.Sprintf("MCP HTTP 桥接返回状态 %d", resp.StatusCode)
		if detail != "" {
			summary += "：" + detail
		}
		return [][]byte{makeMCPBridgeJSONRPCError(requestID, summary, -32000)}
	}
	if readErr != nil {
		if !hasID {
			return nil
		}
		return [][]byte{makeMCPBridgeJSONRPCError(requestID, fmt.Sprintf("MCP HTTP 桥接读取响应失败：%v", readErr), -32000)}
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		return parseSSEPayloads(body)
	}
	return [][]byte{bytes.TrimSpace(body)}
}

// RunMCPStdioBridge 作为独立进程运行 stdio ↔ Streamable HTTP MCP 桥接
func RunMCPStdioBridge() int {
	url := strings.TrimSpace(os.Getenv(envMCPBridgeURL))
	if url == "" {
		_, _ = fmt.Fprintf(os.Stderr, "缺少环境变量 %s，无法启动 MaiBot MCP stdio 桥接。\n", envMCPBridgeURL)
		return 2
	}
	token := strings.TrimSpace(os.Getenv(envMCPBridgeToken))
	timeoutSec := 60.0
	if raw := strings.TrimSpace(os.Getenv(envMCPBridgeTimeout)); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) {
			if parsed < 1.0 {
				parsed = 1.0
			}
			timeoutSec = parsed
		}
	}
	return runMCPStdioBridgeLoop(url, token, time.Duration(timeoutSec*float64(time.Second)), os.Stdin, os.Stdout, mcpBridgeMaxWorkers)
}

func runMCPStdioBridgeLoop(url, token string, timeout time.Duration, in io.Reader, out io.Writer, maxWorkers int) int {
	if maxWorkers < 1 {
		maxWorkers = 1
	}
	client := newMCPBridgeHTTPClient(timeout)
	var writeMu sync.Mutex
	writePayloads := func(responses [][]byte) {
		if len(responses) == 0 {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		for _, payload := range responses {
			singleLine := bytes.TrimSpace(bytes.Join(bytes.Split(bytes.ReplaceAll(payload, []byte("\r\n"), []byte("\n")), []byte("\n")), []byte(" ")))
			if len(singleLine) == 0 {
				continue
			}
			_, _ = out.Write(singleLine)
			_, _ = out.Write([]byte{'\n'})
		}
	}

	jobs := make(chan []byte, maxWorkers*mcpBridgeQueueMultiplier)
	var wg sync.WaitGroup
	for i := 0; i < maxWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for line := range jobs {
				responses := forwardMCPJSONRPCMessage(client, line, url, token)
				writePayloads(responses)
			}
		}()
	}

	reader := bufio.NewReaderSize(in, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			copied := append([]byte(nil), line...)
			jobs <- copied
		}
		if err != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	return 0
}

// buildMCPServerMount 按 Agent 能力构造 HTTP 或 stdio 回退 MCP 挂载配置
func buildMCPServerMount(capabilities map[string]any, httpMount map[string]any, cfg Config) (map[string]any, error) {
	mcpCaps, _ := capabilities["mcpCapabilities"].(map[string]any)
	if supportsHTTP, _ := mcpCaps["http"].(bool); supportsHTTP {
		return cloneAnyMap(httpMount), nil
	}
	if strings.TrimSpace(cfg.ACPRemoteCwd) != "" {
		return nil, fmt.Errorf("外部 Agent 未声明 HTTP MCP 能力，且已配置 acp_remote_cwd，无法使用本机 stdio MCP 桥接挂载麦麦工具")
	}
	executable, err := os.Executable()
	if err != nil || strings.TrimSpace(executable) == "" {
		return nil, fmt.Errorf("外部 Agent 未声明 HTTP MCP 能力，且无法定位当前可执行文件以启动 stdio MCP 桥接: %w", err)
	}
	url := strings.TrimSpace(stringValue(httpMount["url"]))
	if url == "" {
		return nil, fmt.Errorf("本机 MCP HTTP 服务地址为空，无法构造 stdio MCP 桥接")
	}
	token := ""
	if headers, ok := httpMount["headers"].([]any); ok {
		for _, raw := range headers {
			h, _ := raw.(map[string]any)
			if strings.EqualFold(stringValue(h["name"]), "Authorization") {
				val := strings.TrimSpace(stringValue(h["value"]))
				if strings.HasPrefix(val, "Bearer ") {
					token = strings.TrimSpace(strings.TrimPrefix(val, "Bearer "))
				}
			}
		}
	}
	timeoutSec := cfg.ACPTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	envList := []any{
		map[string]any{"name": envMCPBridgeURL, "value": url},
		map[string]any{"name": envMCPBridgeTimeout, "value": strconv.FormatFloat(timeoutSec, 'f', -1, 64)},
	}
	if token != "" {
		envList = append(envList, map[string]any{"name": envMCPBridgeToken, "value": token})
	}
	name := stringValue(httpMount["name"])
	if name == "" {
		name = "maibot-agent"
	}
	return map[string]any{
		"name":    name,
		"command": executable,
		"args":    []any{MCPStdioBridgeFlag},
		"env":     envList,
	}, nil
}
