// Command print54-desktop is the operator desktop GUI (Wails 3 + Vue 3).
// It contains no business logic: every action is sent over the local IPC
// socket to the Print Service, which owns printers, the queue, the outbox and
// the server connection.
package main

import (
	"context"
	"embed"
	"log"
	"os"

	"github.com/wailsapp/wails/v3/pkg/application"

	"printsystem/desktop/service/internal/config"
	"printsystem/desktop/service/internal/queue"
	"printsystem/desktop/service/pkg/ipcclient"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	paths := config.DefaultPaths()
	svc := NewPrintUIService(paths.SocketPath)

	app := application.New(application.Options{
		Name:        "Print54",
		Description: "Print54 — очередь печати на ПК",
		Services: []application.Service{
			application.NewService(svc),
		},
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})
	svc.setApp(app)

	app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:             "main",
		Title:            "Print54 — печать документов",
		Width:            1280,
		Height:           840,
		MinWidth:         960,
		MinHeight:        640,
		BackgroundColour: application.NewRGB(245, 246, 248),
		URL:              "/",
	})

	if err := app.Run(); err != nil {
		log.Println("desktop app stopped with error:", err)
		os.Exit(1)
	}
}

// PrintUIService is a thin typed proxy over the local IPC client.
type PrintUIService struct {
	socketPath string
	client     *ipcclient.Client
	app        *application.App
}

func NewPrintUIService(socketPath string) *PrintUIService {
	return &PrintUIService{socketPath: socketPath, client: ipcclient.New(socketPath)}
}

func (s *PrintUIService) setApp(app *application.App) { s.app = app }

func (s *PrintUIService) SocketPath() string { return s.socketPath }

// FocusWindow brings the single application window to the foreground when a
// new job arrives.
func (s *PrintUIService) FocusWindow() {
	if s.app == nil {
		return
	}
	win, ok := s.app.Window.GetByName("main")
	if !ok || win == nil {
		return
	}
	win.Restore()
	win.Focus()
}

func (s *PrintUIService) Status() (queue.StatusDTO, error) {
	var out queue.StatusDTO
	err := s.client.Call("status", nil, &out)
	return out, err
}

type EnrollParams struct {
	ServerURL   string `json:"server_url"`
	Token       string `json:"token"`
	DisplayName string `json:"display_name"`
}

func (s *PrintUIService) Enroll(p EnrollParams) (queue.StatusDTO, error) {
	var out queue.StatusDTO
	err := s.client.Call("enroll", p, &out)
	return out, err
}

func (s *PrintUIService) ListQueue() ([]queue.JobView, error) {
	out := []queue.JobView{}
	err := s.client.Call("jobs.queue", nil, &out)
	return out, err
}

func (s *PrintUIService) ListHistory(limit int) ([]queue.JobView, error) {
	out := []queue.JobView{}
	err := s.client.Call("jobs.history", map[string]any{"limit": limit}, &out)
	return out, err
}

func (s *PrintUIService) GetJob(jobID string) (queue.JobView, error) {
	var out queue.JobView
	err := s.client.Call("jobs.get", map[string]any{"job_id": jobID}, &out)
	return out, err
}

func (s *PrintUIService) OpenJob(jobID string) (queue.JobView, error) {
	var out queue.JobView
	err := s.client.Call("jobs.open", map[string]any{"job_id": jobID}, &out)
	return out, err
}

func (s *PrintUIService) SaveSettings(in queue.SaveSettingsInput) (queue.JobView, error) {
	var out queue.JobView
	err := s.client.Call("jobs.save_settings", in, &out)
	return out, err
}

func (s *PrintUIService) ResolveConflict(jobID string, useLocal bool) (queue.JobView, error) {
	var out queue.JobView
	err := s.client.Call("jobs.resolve_conflict", map[string]any{"job_id": jobID, "use_local": useLocal}, &out)
	return out, err
}

func (s *PrintUIService) DeleteJob(jobID string) (queue.JobView, error) {
	var out queue.JobView
	err := s.client.Call("jobs.delete", map[string]any{"job_id": jobID}, &out)
	return out, err
}

func (s *PrintUIService) StartPrint(jobID string) (queue.JobView, error) {
	var out queue.JobView
	err := s.client.Call("jobs.print", map[string]any{"job_id": jobID}, &out)
	return out, err
}

func (s *PrintUIService) GetPreview(jobID string) (queue.PreviewResult, error) {
	var out queue.PreviewResult
	err := s.client.Call("jobs.preview", map[string]any{"job_id": jobID}, &out)
	return out, err
}

func (s *PrintUIService) ListPrinters() ([]queue.PrinterInfoView, error) {
	out := []queue.PrinterInfoView{}
	err := s.client.Call("printers.list", nil, &out)
	return out, err
}

func (s *PrintUIService) RefreshPrinters() ([]queue.PrinterInfoView, error) {
	out := []queue.PrinterInfoView{}
	err := s.client.CallContext(context.Background(), "printers.refresh", nil, &out)
	return out, err
}

func (s *PrintUIService) SetPrinterPublished(osPrinterKey string, published bool) ([]queue.PrinterInfoView, error) {
	out := []queue.PrinterInfoView{}
	err := s.client.Call("printers.set_published", map[string]any{"os_printer_key": osPrinterKey, "published": published}, &out)
	return out, err
}

func (s *PrintUIService) RenamePrinter(osPrinterKey string, displayName string) ([]queue.PrinterInfoView, error) {
	out := []queue.PrinterInfoView{}
	err := s.client.Call("printers.rename", map[string]any{"os_printer_key": osPrinterKey, "display_name": displayName}, &out)
	return out, err
}

func (s *PrintUIService) PollEvents(cursor int64) (queue.EventsPollResult, error) {
	var out queue.EventsPollResult
	err := s.client.Call("events.poll", map[string]any{"cursor": cursor}, &out)
	return out, err
}
