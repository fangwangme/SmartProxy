package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/fangwangme/SmartProxy/internal/app"
	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/logging"
)

func serve(root string, opts options, restoreMode string, stderr io.Writer) int {
	cfg, err := loadConfig(opts, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	logDir, err := config.ResolvePath(root, cfg.Logging.Dir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	interactive := false
	if info, err := os.Stderr.Stat(); err == nil {
		interactive = info.Mode()&os.ModeCharDevice != 0
	}
	logger, sink, err := logging.New(logDir, cfg.Logging.BaseName, cfg.Logging.RetentionDays, opts.debug, interactive)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer sink.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var onReady func()
	if opts.readyFD > 0 {
		ready := os.NewFile(uintptr(opts.readyFD), "smartproxy-ready")
		if ready != nil {
			onReady = func() {
				_, _ = ready.Write([]byte{1})
				_ = ready.Close()
			}
		}
	}
	err = app.Run(ctx, app.RunOptions{
		Root:        root,
		ConfigPath:  opts.config,
		RestoreMode: restoreMode,
		OnReady:     onReady,
	}, logger)
	if err != nil {
		logger.Error("service stopped", "error", err)
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
