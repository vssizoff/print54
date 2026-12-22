// Command printservice is the local Print Service for a print PC. It owns all
// access to OS printers, keeps the durable SQLite queue/outbox and serves the
// desktop GUI over a local IPC socket (Unix socket or Windows Named Pipe).
// It never opens a local TCP port and never prints automatically.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"printsystem/desktop/service/internal/adapter"
	"printsystem/desktop/service/internal/config"
	"printsystem/desktop/service/internal/ipc"
	"printsystem/desktop/service/internal/queue"
	"printsystem/desktop/service/pkg/ipcclient"
)

func main() {
	if len(os.Args) < 2 {
		runService()
		return
	}
	switch os.Args[1] {
	case "run", "service":
		runService()
	case "status":
		runStatus()
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stderr, "printservice [run|status]")
	default:
		runService()
	}
}

func newLogger() *slog.Logger {
	h := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	return slog.New(h)
}

func runService() {
	if maybeRunAsWindowsService() {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if !runServiceContext(ctx) {
		os.Exit(1)
	}
}

// runServiceContext runs the Print Service until ctx is cancelled or the local
// IPC listener fails. It returns false on startup/runtime failure.
func runServiceContext(ctx context.Context) bool {
	log := newLogger()
	paths := config.DefaultPaths()
	eng, err := queue.New(paths, adapter.NewPlatform(), log)
	if err != nil {
		log.Error("failed to initialize print service", "error", err)
		return false
	}
	defer eng.Close()

	srv, err := ipc.NewServer(eng, paths.SocketPath, log)
	if err != nil {
		log.Error("failed to create local IPC listener", "error", err)
		return false
	}

	eng.Start(ctx)
	log.Info("print service started", "socket", paths.SocketPath, "data_dir", paths.DataDir, "adapter", eng.Adapter().Name())

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()
	ok := true
	select {
	case <-ctx.Done():
		log.Info("shutting down print service")
	case err := <-serveErr:
		if err != nil {
			log.Error("ipc server stopped with error", "error", err)
			ok = false
		}
	}
	srv.Close()
	return ok
}

func runStatus() {
	paths := config.DefaultPaths()
	client := ipcclient.New(paths.SocketPath)
	client.Timeout = 5 * time.Second
	var st queue.StatusDTO
	if err := client.Call("status", nil, &st); err == nil {
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
		return
	} else {
		var re *ipcclient.RemoteError
		if !errors.As(err, &re) {
			cfg, _ := config.Load(paths.ConfigPath)
			fmt.Printf("Служба не запущена (сокет %s). Конфигурация: enrolled=%v server=%s\n", paths.SocketPath, cfg.Enrolled(), cfg.ServerURL)
			return
		}
		fmt.Fprintln(os.Stderr, "ошибка:", err)
		os.Exit(1)
	}
}
