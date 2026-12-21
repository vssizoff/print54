// Command printservice is the local Print Service for a print PC. It owns all
// access to OS printers, keeps the durable SQLite queue/outbox and serves the
// desktop GUI over a local IPC socket (Unix socket or Windows Named Pipe).
// It never opens a local TCP port and never prints automatically.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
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
	case "enroll":
		runEnroll(os.Args[2:])
	case "status":
		runStatus()
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stderr, "printservice [run|enroll --server URL --token TOKEN [--name NAME]|status]")
	default:
		runService()
	}
}

func newLogger() *slog.Logger {
	h := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})
	return slog.New(h)
}

func runService() {
	log := newLogger()
	paths := config.DefaultPaths()
	eng, err := queue.New(paths, adapter.NewPlatform(), log)
	if err != nil {
		log.Error("failed to initialize print service", "error", err)
		os.Exit(1)
	}
	defer eng.Close()

	srv, err := ipc.NewServer(eng, paths.SocketPath, log)
	if err != nil {
		log.Error("failed to create local IPC listener", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	eng.Start(ctx)
	log.Info("print service started", "socket", paths.SocketPath, "data_dir", paths.DataDir, "adapter", eng.Adapter().Name())

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ctx) }()
	select {
	case <-ctx.Done():
		log.Info("shutting down print service")
	case err := <-serveErr:
		if err != nil {
			log.Error("ipc server stopped with error", "error", err)
		}
		stop()
	}
	srv.Close()
}

func runEnroll(args []string) {
	fs := flag.NewFlagSet("enroll", flag.ExitOnError)
	server := fs.String("server", "", "server base URL (http:// or https://)")
	token := fs.String("token", "", "one-time PC registration token")
	name := fs.String("name", "", "display name for this PC")
	_ = fs.Parse(args)
	if strings.TrimSpace(*server) == "" || strings.TrimSpace(*token) == "" {
		fmt.Fprintln(os.Stderr, "использование: printservice enroll --server URL --token TOKEN [--name NAME]")
		os.Exit(2)
	}
	paths := config.DefaultPaths()
	log := newLogger()
	eng, err := queue.New(paths, adapter.NewPlatform(), log)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ошибка инициализации:", err)
		os.Exit(1)
	}
	defer eng.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, err := eng.Enroll(ctx, *server, *token, *name)
	if err != nil {
		fmt.Fprintln(os.Stderr, "регистрация не выполнена:", err)
		os.Exit(1)
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	fmt.Println(string(b))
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
