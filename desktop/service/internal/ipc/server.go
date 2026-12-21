// Package ipc exposes the print service's local JSON command API over a Unix
// domain socket (Linux) or Named Pipe (Windows). It contains only transport
// decoding and dispatch; all business rules live in the queue engine.
package ipc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"printsystem/desktop/service/internal/apperr"
	"printsystem/desktop/service/internal/queue"
	"printsystem/desktop/service/pkg/ipcclient"
)

type Server struct {
	engine   *queue.Engine
	path     string
	listener net.Listener
	log      *slog.Logger
	wg       sync.WaitGroup
}

func NewServer(engine *queue.Engine, path string, log *slog.Logger) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	ln, err := listen(path)
	if err != nil {
		return nil, err
	}
	return &Server{engine: engine, path: path, listener: ln, log: log}, nil
}

func (s *Server) Path() string { return s.path }

func (s *Server) Serve(ctx context.Context) error {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			s.handleConn(ctx, c)
		}(conn)
	}
}

func (s *Server) Close() {
	_ = s.listener.Close()
	s.wg.Wait()
	cleanupListen(s.path)
}

func (s *Server) handleConn(parent context.Context, conn net.Conn) {
	defer conn.Close()
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("ipc handler panic recovered")
		}
	}()
	_ = conn.SetDeadline(time.Now().Add(120 * time.Second))
	dec := json.NewDecoder(io.LimitReader(conn, 4<<20))
	var req ipcclient.Request
	if err := dec.Decode(&req); err != nil {
		return
	}
	if strings.TrimSpace(req.Method) == "" {
		s.writeError(conn, req.ID, apperr.New(apperr.CodeValidation, "метод не указан"))
		return
	}
	ctx, cancel := context.WithTimeout(parent, 110*time.Second)
	defer cancel()
	result, err := s.dispatch(ctx, req.Method, req.Params)
	if err != nil {
		s.writeError(conn, req.ID, err)
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		s.writeError(conn, req.ID, apperr.New(apperr.CodeInternal, "не удалось сериализовать ответ"))
		return
	}
	_ = json.NewEncoder(conn).Encode(ipcclient.Response{ID: req.ID, OK: true, Result: raw})
}

func (s *Server) writeError(conn net.Conn, id int64, err error) {
	resp := ipcclient.Response{ID: id, OK: false}
	var ae *apperr.Error
	if errors.As(err, &ae) {
		resp.Error = &ipcclient.Error{Code: ae.Code, Message: ae.Message, Details: ae.Details}
	} else {
		msg := strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\n", " "), "\r", " ")
		if len(msg) > 400 {
			msg = msg[:400] + "…"
		}
		resp.Error = &ipcclient.Error{Code: apperr.CodeInternal, Message: msg}
	}
	_ = json.NewEncoder(conn).Encode(resp)
}

func decodeParams(raw json.RawMessage, out any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return apperr.Validation("некорректные параметры запроса")
	}
	return nil
}

func (s *Server) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "status":
		return s.engine.Status(), nil
	case "enroll":
		var p struct {
			ServerURL   string `json:"server_url"`
			Token       string `json:"token"`
			DisplayName string `json:"display_name"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.Enroll(ctx, p.ServerURL, p.Token, p.DisplayName)
	case "printers.list":
		return s.engine.ListPrinterViews()
	case "printers.refresh":
		if err := s.engine.RefreshPrinters(ctx); err != nil {
			return nil, err
		}
		return s.engine.ListPrinterViews()
	case "printers.set_published":
		var p struct {
			OSPrinterKey string `json:"os_printer_key"`
			Published    bool   `json:"published"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		if _, err := s.engine.SetPrinterPublished(p.OSPrinterKey, p.Published); err != nil {
			return nil, err
		}
		return s.engine.ListPrinterViews()
	case "printers.rename":
		var p struct {
			OSPrinterKey string `json:"os_printer_key"`
			DisplayName  string `json:"display_name"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		if _, err := s.engine.RenamePrinter(p.OSPrinterKey, p.DisplayName); err != nil {
			return nil, err
		}
		return s.engine.ListPrinterViews()
	case "jobs.queue":
		return s.engine.ListQueue()
	case "jobs.history":
		var p struct {
			Limit int `json:"limit"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.ListHistory(p.Limit)
	case "jobs.get":
		var p struct {
			JobID string `json:"job_id"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.GetJobView(p.JobID)
	case "jobs.open":
		var p struct {
			JobID string `json:"job_id"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.OpenJob(ctx, p.JobID)
	case "jobs.save_settings":
		var p queue.SaveSettingsInput
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.SaveJobSettings(ctx, p)
	case "jobs.resolve_conflict":
		var p queue.ResolveConflictInput
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.ResolveConflict(ctx, p)
	case "jobs.delete":
		var p queue.DeleteInput
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.DeleteJob(ctx, p)
	case "jobs.print":
		var p queue.PrintInput
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.StartPrint(ctx, p)
	case "jobs.preview":
		var p struct {
			JobID string `json:"job_id"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.GetPreview(p.JobID)
	case "events.poll":
		var p struct {
			Cursor int64 `json:"cursor"`
		}
		if err := decodeParams(raw, &p); err != nil {
			return nil, err
		}
		return s.engine.PollEvents(p.Cursor)
	default:
		return nil, apperr.New(apperr.CodeNotFound, fmt.Sprintf("неизвестный IPC-метод: %s", method))
	}
}
