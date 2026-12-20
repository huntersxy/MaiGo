package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"MaiGo/internal/common/version"
	processmanager "MaiGo/internal/manager/process"
)

func main() {
	if len(os.Args) >= 2 && (os.Args[1] == "--version" || os.Args[1] == "version") {
		fmt.Printf("MaiGo Manager %s\n", version.String())
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "run" {
		fmt.Fprintln(os.Stderr, "用法: maigo-manager run [--app 路径] [--data-dir 实例目录] [--health-url 地址]")
		os.Exit(2)
	}

	flags := flag.NewFlagSet("maigo-manager run", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	app := flags.String("app", "", "MaiGo 宿主可执行文件")
	dataDir := flags.String("data-dir", os.Getenv("MAIBOT_INSTANCE_DIR"), "实例目录")
	updateRoot := flags.String("update-root", os.Getenv("MAIBOT_SOURCE_ROOT"), "自更新根目录，留空使用实例目录")
	healthURL := flags.String("health-url", "", "健康检查地址，留空使用 MAIBOT_HOST_PORT")
	readyPath := flags.String("ready-path", "", "Worker ready 状态文件，留空使用实例目录/temp/host-status.json")
	readyTimeout := flags.Duration("ready-timeout", 0, "启动健康检查超时")
	if err := flags.Parse(os.Args[2:]); err != nil {
		os.Exit(2)
	}
	if *app == "" {
		fmt.Fprintln(os.Stderr, "maigo-manager 缺少 --app")
		os.Exit(2)
	}
	args := flags.Args()
	if len(args) == 0 {
		args = []string{"run", "-d", *dataDir}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := processmanager.Run(ctx, processmanager.Config{
		App:          *app,
		DataDir:      *dataDir,
		UpdateRoot:   *updateRoot,
		Args:         args,
		HealthURL:    *healthURL,
		ReadyPath:    *readyPath,
		ReadyTimeout: *readyTimeout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
