package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/auth"
	"printsystem/server/internal/bot"
	"printsystem/server/internal/config"
	"printsystem/server/internal/convertclient"
	"printsystem/server/internal/db"
	"printsystem/server/internal/devices"
	"printsystem/server/internal/httpapi"
	"printsystem/server/internal/jobs"
	"printsystem/server/internal/printers"
	"printsystem/server/internal/storage"
	"printsystem/server/internal/telegram"
	"printsystem/server/internal/telegramoutbox"
)

func main() {
	cfgPath := flag.String("config", envOr("CONFIG_PATH", "config/server.yaml"), "path to YAML config")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Error("failed to load config", "error", err.Error())
		os.Exit(1)
	}
	if cfg.DatabaseURL == "" {
		log.Error("DATABASE_URL is not set")
		os.Exit(1)
	}
	if cfg.BotToken == "" {
		log.Warn("TELEGRAM_BOT_TOKEN is empty: Telegram bot is disabled, Mini App auth will fail")
	}
	if !cfg.Server.AllowPlainHTTP && !strings.HasPrefix(cfg.Server.PublicBaseURL, "https://") {
		log.Error("public_base_url must be https when allow_plain_http is false")
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := connectWithRetry(ctx, cfg.DatabaseURL, log)
	if err != nil {
		log.Error("database connection failed", "error", err.Error())
		os.Exit(1)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		log.Error("database migration failed", "error", err.Error())
		os.Exit(1)
	}
	usersSvc := auth.NewService(pool, cfg.Telegram.AdminIDs)
	if err := usersSvc.InitSettings(ctx, true, time.Now().UTC()); err != nil {
		log.Error("init system settings failed", "error", err.Error())
		os.Exit(1)
	}

	store, err := storage.New(cfg.Storage.Root)
	if err != nil {
		log.Error("storage init failed", "error", err.Error())
		os.Exit(1)
	}

	tgClient := telegram.NewClient(cfg.Telegram.APIBaseURL, cfg.Telegram.FileBaseURL, cfg.BotToken)
	outbox := telegramoutbox.New(pool, tgClient, log)

	hub := httpapi.NewHub()
	devicesSvc := devices.New(pool, cfg.Telegram.AdminIDs, time.Duration(cfg.Devices.EnrollmentTTLHours)*time.Hour, cfg.ConnectionLease, cfg.Heartbeat)
	devicesSvc.SetEventHook(func(pcID string, evt contracts.DeviceEvent) {
		hub.Publish(pcID, evt)
	})
	printersSvc := printers.New(pool)
	jobsSvc := jobs.New(pool, jobs.Options{
		Store: store, Outbox: outbox, Devices: devicesSvc, Printers: printersSvc, Log: log,
		PublicURL:  cfg.Server.PublicBaseURL,
		Expiration: time.Duration(cfg.Jobs.ExpirationDays) * 24 * time.Hour,
		Warning:    time.Duration(cfg.Jobs.ExpirationWarningHours) * time.Hour,
		History:    time.Duration(cfg.Jobs.HistoryDays) * 24 * time.Hour,
		Lease:      cfg.ConnectionLease,
	})
	tokens := auth.NewTokenManager(cfg.SessionSecret, time.Duration(cfg.Server.SessionTTLMinutes)*time.Minute)
	api := httpapi.New(httpapi.Deps{
		Config: cfg, Log: log, Pool: pool, Store: store, Tokens: tokens, Users: usersSvc,
		Devices: devicesSvc, Printers: printersSvc, Jobs: jobsSvc, Outbox: outbox, Hub: hub,
	})
	convClient := convertclient.New(cfg.Converter.Endpoint, cfg.ConverterTimeout)
	botSvc := bot.New(bot.Deps{
		Config: bot.Config{
			AdminIDs: cfg.Telegram.AdminIDs, PublicBaseURL: cfg.Server.PublicBaseURL,
			MiniAppPath: cfg.Telegram.MiniAppPath, MaxSourceBytes: cfg.Storage.MaxSourceFileBytes,
			MediaGroupQuiet: cfg.MediaGroupQuiet, PollingTimeout: cfg.PollingTimeout,
		},
		Client: tgClient, Auth: usersSvc, Devices: devicesSvc, Jobs: jobsSvc, Convert: convClient, Pool: pool, Log: log,
	})

	httpSrv := &http.Server{
		Addr:              cfg.Server.ListenAddress,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.RequestTimeout,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       90 * time.Second,
	}

	var wg sync.WaitGroup
	run := func(name string, fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}
	run("outbox", func() { outbox.Run(ctx) })
	run("retention", func() { jobsSvc.RunRetentionLoop(ctx, 15*time.Second) })
	run("bot", func() { botSvc.Run(ctx) })
	run("http", func() {
		log.Info("server listening", "addr", cfg.Server.ListenAddress, "public_base_url", cfg.Server.PublicBaseURL)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server failed", "error", err.Error())
			stop()
		}
	})

	<-ctx.Done()
	log.Info("shutting down")
	shCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shCtx)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	log.Info("stopped")
}

func connectWithRetry(ctx context.Context, url string, log *slog.Logger) (*pgxpool.Pool, error) {
	var lastErr error
	for attempt := 1; attempt <= 30; attempt++ {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		pool, err := pgxpool.New(pctx, url)
		if err == nil {
			err = pool.Ping(pctx)
		}
		cancel()
		if err == nil {
			return pool, nil
		}
		lastErr = err
		log.Warn("waiting for database", "attempt", attempt, "error", err.Error())
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, lastErr
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
