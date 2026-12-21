package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"printsystem/contracts"
	"printsystem/converter/assets"
	"printsystem/converter/internal/convert"
)

type server struct {
	svc *convert.Service
	log *slog.Logger
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg}})
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if _, err := os.Stat(s.svc.SofficePath); err != nil {
		// soffice may be a bare command in PATH
		if _, lookErr := lookPath(s.svc.SofficePath); lookErr != nil {
			writeError(w, http.StatusServiceUnavailable, "CONVERTER_NOT_READY", "LibreOffice not found")
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
}

func lookPath(name string) (string, error) {
	if len(name) > 0 && (name[0] == '/' || name[0] == '.') {
		return name, nil
	}
	for _, dir := range []string{"/usr/local/bin", "/usr/bin", "/bin"} {
		p := dir + "/" + name
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("not found")
}

func (s *server) handleNormalize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "POST required")
		return
	}
	const maxBody = contracts.MaxSourceFileBytes + 2<<20
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "BAD_REQUEST", "invalid multipart request")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	kind := contracts.SourceKind(r.FormValue("kind"))
	var in convert.Input
	in.Kind = kind
	if kind == contracts.KindText {
		in.Text = r.FormValue("text")
		if len(in.Text) == 0 {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "empty text")
			return
		}
	} else {
		files, names, err := readFiles(r.MultipartForm, "files")
		if err != nil {
			writeError(w, http.StatusBadRequest, "BAD_REQUEST", err.Error())
			return
		}
		if len(files) == 0 {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "no files provided")
			return
		}
		total := 0
		for _, f := range files {
			total += len(f)
		}
		if total > contracts.MaxSourceFileBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "payload exceeds 20 MB")
			return
		}
		if kind == contracts.KindUnknown || kind == "" {
			// Detect from actual bytes when the caller did not specify a kind.
			detected, derr := contracts.DetectSourceKind(files[0])
			if derr != nil {
				writeError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_FILE", derr.Error())
				return
			}
			in.Kind = detected
		}
		in.Files = files
		in.Names = names
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	res, err := s.svc.Normalize(ctx, in)
	if err != nil {
		switch {
		case errors.Is(err, contracts.ErrPasswordProtectedPDF):
			writeError(w, http.StatusUnprocessableEntity, "PDF_PASSWORD_PROTECTED", "PDF защищён паролем")
		case errors.Is(err, contracts.ErrUnsupportedFile), errors.Is(err, convert.ErrUnsupported):
			writeError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_FILE", err.Error())
		case errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout, "CONVERSION_TIMEOUT", "превышено время конвертации")
		default:
			s.log.Warn("conversion failed", "kind", in.Kind, "error", err.Error())
			writeError(w, http.StatusUnprocessableEntity, "CONVERSION_FAILED", "не удалось преобразовать документ")
		}
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("X-Page-Count", strconv.Itoa(res.PageCount))
	w.Header().Set("X-PDF-SHA256", res.SHA256)
	w.Header().Set("Content-Length", strconv.Itoa(len(res.PDF)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(res.PDF)
}

func readFiles(form *multipart.Form, field string) ([][]byte, []string, error) {
	if form == nil {
		return nil, nil, nil
	}
	var out [][]byte
	var names []string
	for _, fh := range form.File[field] {
		f, err := fh.Open()
		if err != nil {
			return nil, nil, err
		}
		data, err := io.ReadAll(io.LimitReader(f, contracts.MaxSourceFileBytes+1))
		f.Close()
		if err != nil {
			return nil, nil, err
		}
		out = append(out, data)
		names = append(names, fh.Filename)
	}
	return out, names, nil
}

func main() {
	addr := flag.String("listen", envOr("CONVERTER_LISTEN", ":8090"), "listen address")
	soffice := flag.String("soffice", envOr("SOFFICE_PATH", "soffice"), "LibreOffice binary")
	workDir := flag.String("work-dir", envOr("CONVERTER_WORK_DIR", os.TempDir()), "temporary conversion directory")
	maxPar := flag.Int("max-parallel", envInt("CONVERTER_MAX_PARALLEL", 2), "max parallel conversions")
	timeoutSec := flag.Int("timeout-seconds", envInt("CONVERTER_TIMEOUT_SECONDS", 120), "per conversion timeout")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	svc := convert.NewService(*soffice, *maxPar, time.Duration(*timeoutSec)*time.Second, *workDir, assets.DejaVuSansTTF)
	srv := &server{svc: svc, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", srv.handleHealth)
	mux.HandleFunc("/v1/normalize", srv.handleNormalize)

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shCtx)
	}()
	log.Info("converter listening", "addr", *addr, "soffice", *soffice, "max_parallel", *maxPar)
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("converter stopped", "error", err)
		os.Exit(1)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
