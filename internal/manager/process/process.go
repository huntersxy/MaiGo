package process

// Package process 持有稳定的 maigo-manager 进程职责。
// Manager 负责启动版本化 MaiGo、承接待执行自更新并在更新后重新拉起宿主。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	selfupdate "MaiGo/internal/common/self_update"
)

const (
	managerModeEnv       = "MAIGO_MANAGER_MODE"
	defaultReadyTimeout  = 90 * time.Second
	defaultHealthTimeout = 2 * time.Second
	childStopTimeout     = 90 * time.Second
)

// Config 是 Manager 的进程监督配置。
type Config struct {
	App          string
	DataDir      string
	UpdateRoot   string
	Args         []string
	HealthURL    string
	ReadyPath    string
	ReadyTimeout time.Duration
}

type activeBinary struct {
	BinaryPath  string  `json:"binary_path"`
	ActivatedAt float64 `json:"activated_at"`
}

// Run 启动并监督 MaiGo 宿主。更新请求由宿主写入后，宿主先退出，Manager 再执行更新并拉起新版本。
func Run(ctx context.Context, cfg Config) error {
	if err := normalizeConfig(&cfg); err != nil {
		return err
	}
	activeApp := cfg.App
	if persisted := readActiveBinary(cfg.UpdateRoot); persisted != "" {
		activeApp = persisted
	}

	for {
		candidate := activeApp
		updated, err := applyPendingUpdate(ctx, cfg.UpdateRoot)
		if err != nil {
			fmt.Fprintf(os.Stderr, "maigo-manager 更新失败，将继续使用当前版本：%v\n", err)
		} else if updated != "" {
			candidate = updated
		}

		ready, childErr := runChild(ctx, cfg, candidate)
		if ctx.Err() != nil {
			return nil
		}
		if !ready && candidate != cfg.App {
			fmt.Fprintf(os.Stderr, "maigo-manager 新版本未就绪，回退到 %s\n", cfg.App)
			rollbackCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
			rollbackErr := selfupdate.RollbackLastSourceUpdate(rollbackCtx, cfg.UpdateRoot)
			cancel()
			if rollbackErr != nil {
				return fmt.Errorf("新版本启动失败且源码回滚失败：%w", rollbackErr)
			}
			_ = clearActiveBinary(cfg.UpdateRoot)
			_ = os.Remove(selfupdate.PendingBinaryPath(cfg.UpdateRoot))
			activeApp = cfg.App
			continue
		}
		if ready && updated != "" {
			if err := writeActiveBinary(cfg.UpdateRoot, updated); err != nil {
				return fmt.Errorf("记录已启用二进制失败：%w", err)
			}
			_ = os.Remove(selfupdate.PendingBinaryPath(cfg.UpdateRoot))
			activeApp = updated
		}

		if updatePending(cfg.DataDir) {
			continue
		}
		if childErr != nil {
			return childErr
		}
		return nil
	}
}

func normalizeConfig(cfg *Config) error {
	if strings.TrimSpace(cfg.App) == "" {
		return errors.New("maigo-manager 缺少应用路径")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("maigo-manager 缺少实例目录")
	}
	app, err := filepath.Abs(cfg.App)
	if err != nil {
		return fmt.Errorf("解析应用路径失败：%w", err)
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("解析实例目录失败：%w", err)
	}
	if info, statErr := os.Stat(app); statErr != nil || info.IsDir() {
		if statErr == nil {
			statErr = errors.New("应用路径是目录")
		}
		return fmt.Errorf("应用不可执行：%w", statErr)
	}
	cfg.App = app
	cfg.DataDir = dataDir
	if strings.TrimSpace(cfg.UpdateRoot) == "" {
		cfg.UpdateRoot = strings.TrimSpace(os.Getenv("MAIBOT_SOURCE_ROOT"))
	}
	if strings.TrimSpace(cfg.UpdateRoot) == "" {
		cfg.UpdateRoot = dataDir
	} else if cfg.UpdateRoot, err = filepath.Abs(cfg.UpdateRoot); err != nil {
		return fmt.Errorf("解析更新根目录失败：%w", err)
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = defaultReadyTimeout
	}
	if cfg.HealthURL == "" {
		cfg.HealthURL = defaultHealthURL()
	}
	if cfg.ReadyPath == "" {
		cfg.ReadyPath = filepath.Join(dataDir, "temp", "host-status.json")
	}
	return nil
}

func defaultHealthURL() string {
	port := strings.TrimSpace(os.Getenv("MAIBOT_HOST_PORT"))
	if value, err := strconv.Atoi(port); err != nil || value < 1 || value > 65535 {
		port = "8001"
	}
	return "http://127.0.0.1:" + port + "/health"
}

func applyPendingUpdate(ctx context.Context, root string) (string, error) {
	if !updatePending(root) {
		return "", nil
	}
	applyCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()
	result, err := selfupdate.ApplyPending(applyCtx, root)
	if err != nil {
		if result != nil && result.RolledBack {
			return "", fmt.Errorf("%s（已回滚）", err)
		}
		return "", err
	}
	raw, err := os.ReadFile(selfupdate.PendingBinaryPath(root))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	var marker struct {
		BinaryPath string `json:"binary_path"`
	}
	if err := json.Unmarshal(raw, &marker); err != nil {
		return "", err
	}
	if marker.BinaryPath == "" {
		return "", errors.New("自更新没有生成二进制路径")
	}
	info, err := os.Stat(marker.BinaryPath)
	if err != nil || info.IsDir() {
		if err == nil {
			err = errors.New("二进制路径是目录")
		}
		return "", fmt.Errorf("自更新二进制不可用：%w", err)
	}
	return marker.BinaryPath, nil
}

func runChild(ctx context.Context, cfg Config, app string) (bool, error) {
	command := exec.Command(app, cfg.Args...)
	command.Dir = cfg.DataDir
	command.Env = append(os.Environ(), managerModeEnv+"=1")
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		return false, fmt.Errorf("启动 MaiGo 失败：%w", err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()

	if cfg.HealthURL == "" {
		return true, <-done
	}
	deadline := time.NewTimer(cfg.ReadyTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return false, childError(app, err)
		case <-ctx.Done():
			stopProcess(command, done)
			return false, nil
		case <-deadline.C:
			stopProcess(command, done)
			return false, fmt.Errorf("MaiGo 在 %s 内没有通过健康检查：%s", cfg.ReadyTimeout, cfg.HealthURL)
		case <-ticker.C:
			if healthOK(cfg.HealthURL) && readyOK(cfg.ReadyPath) {
				fmt.Fprintf(os.Stdout, "maigo-manager 已确认 MaiGo 就绪：%s\n", app)
				err := waitChild(ctx, command, done)
				return true, childError(app, err)
			}
		}
	}
}

func waitChild(ctx context.Context, command *exec.Cmd, done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stopProcess(command, done)
		return nil
	}
}

func childError(app string, err error) error {
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			return fmt.Errorf("MaiGo 进程退出，路径 %s，状态 %d", app, status.ExitStatus())
		}
	}
	return fmt.Errorf("MaiGo 进程退出，路径 %s：%w", app, err)
}

func stopProcess(command *exec.Cmd, done <-chan error) {
	if command.Process == nil {
		return
	}
	_ = command.Process.Signal(os.Interrupt)
	timer := time.NewTimer(childStopTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		_ = command.Process.Kill()
		<-done
	}
}

func healthOK(url string) bool {
	client := http.Client{Timeout: defaultHealthTimeout}
	response, err := client.Get(url)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	return response.StatusCode >= http.StatusOK && response.StatusCode < http.StatusMultipleChoices
}

func readyOK(path string) bool {
	if strings.TrimSpace(path) == "" {
		return true
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil {
		return false
	}
	var status struct {
		Phase string `json:"phase"`
	}
	return json.Unmarshal(raw, &status) == nil && status.Phase == "ready"
}

func updatePending(root string) bool {
	_, err := os.Stat(selfupdate.PendingPath(root))
	return err == nil
}

func readActiveBinary(root string) string {
	raw, err := os.ReadFile(selfupdate.ActiveBinaryPath(root))
	if err != nil {
		return ""
	}
	var marker activeBinary
	if json.Unmarshal(raw, &marker) != nil || marker.BinaryPath == "" {
		return ""
	}
	path, err := filepath.Abs(marker.BinaryPath)
	if err != nil {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	return path
}

func writeActiveBinary(root, path string) error {
	if err := os.MkdirAll(selfupdate.StateDir(root), 0o755); err != nil {
		return err
	}
	marker := activeBinary{BinaryPath: path, ActivatedAt: float64(time.Now().UnixNano()) / 1e9}
	raw, err := json.MarshalIndent(marker, "", "  ")
	if err != nil {
		return err
	}
	temporary := selfupdate.ActiveBinaryPath(root) + ".tmp"
	if err := os.WriteFile(temporary, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(temporary, selfupdate.ActiveBinaryPath(root)); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}

func clearActiveBinary(root string) error {
	err := os.Remove(selfupdate.ActiveBinaryPath(root))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
