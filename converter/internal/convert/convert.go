package convert

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
	"printsystem/contracts"
)

var (
	ErrUnsupported      = errors.New("unsupported input")
	ErrConversionFailed = errors.New("conversion failed")
)

// Input is a single normalization request. Either Files+Kind or Text is set.
type Input struct {
	Kind  SourceKind
	Files [][]byte
	Names []string
	Text  string
}

type SourceKind = contracts.SourceKind

// Result holds the normalized PDF.
type Result struct {
	PDF       []byte
	PageCount int
	SHA256    string
}

// Service performs document conversion with bounded concurrency and unique
// temporary LibreOffice profiles per job.
type Service struct {
	SofficePath string
	Timeout     time.Duration
	WorkDir     string
	fontTTF     []byte
	sem         chan struct{}
}

func NewService(sofficePath string, maxParallel int, timeout time.Duration, workDir string, fontTTF []byte) *Service {
	if sofficePath == "" {
		sofficePath = "soffice"
	}
	if maxParallel < 1 {
		maxParallel = 1
	}
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if workDir == "" {
		workDir = os.TempDir()
	}
	return &Service{
		SofficePath: sofficePath,
		Timeout:     timeout,
		WorkDir:     workDir,
		fontTTF:     fontTTF,
		sem:         make(chan struct{}, maxParallel),
	}
}

// Normalize converts supported input to a validated PDF and returns its page count.
func (s *Service) Normalize(ctx context.Context, in Input) (Result, error) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}

	var (
		pdf []byte
		err error
	)
	switch in.Kind {
	case contracts.KindText:
		pdf, err = s.textToPDF(in.Text)
	case contracts.KindJPEG, contracts.KindPNG, contracts.KindWebP, contracts.KindTIFF:
		pdf, err = s.imagesToPDF(in.Files)
	case contracts.KindPDF:
		if len(in.Files) != 1 {
			return Result{}, fmt.Errorf("%w: ожидается один PDF", ErrUnsupported)
		}
		// Validate and reject password-protected PDFs; the validated bytes are
		// the canonical normalized PDF used for preview and printing.
		if _, err := ValidatePDF(ctx, in.Files[0]); err != nil {
			return Result{}, err
		}
		pdf = in.Files[0]
	case contracts.KindDOC, contracts.KindDOCX, contracts.KindODT:
		if len(in.Files) != 1 {
			return Result{}, fmt.Errorf("%w: ожидается один офисный документ", ErrUnsupported)
		}
		// Guard against mis-labeled or corrupt containers before invoking LO.
		detected, derr := contracts.DetectSourceKind(in.Files[0])
		if derr != nil || detected != in.Kind {
			return Result{}, fmt.Errorf("%w: содержимое не соответствует типу %s", ErrUnsupported, in.Kind)
		}
		pdf, err = s.officeToPDF(ctx, in.Kind, in.Files[0], in.Names)
	default:
		return Result{}, fmt.Errorf("%w: тип %s не поддерживается конвертером", ErrUnsupported, in.Kind)
	}
	if err != nil {
		return Result{}, err
	}
	pages, err := ValidatePDF(ctx, pdf)
	if err != nil {
		return Result{}, fmt.Errorf("%w: результат не является корректным PDF: %v", ErrConversionFailed, err)
	}
	sum := sha256.Sum256(pdf)
	return Result{PDF: pdf, PageCount: pages, SHA256: "sha256:" + hex.EncodeToString(sum[:])}, nil
}

// ValidatePDF validates a PDF, rejects any encrypted/password-protected file
// and returns its page count.
func ValidatePDF(ctx context.Context, data []byte) (int, error) {
	if len(data) == 0 {
		return 0, fmt.Errorf("%w: пустой PDF", ErrConversionFailed)
	}
	conf := model.NewDefaultConfiguration()
	if err := api.Validate(ctx, bytes.NewReader(data), conf, nil); err != nil {
		if isPasswordErr(err) {
			return 0, contracts.ErrPasswordProtectedPDF
		}
		return 0, fmt.Errorf("%w: повреждённый PDF", ErrConversionFailed)
	}
	conf2 := model.NewDefaultConfiguration()
	pc, err := pdfcpu.Read(ctx, bytes.NewReader(data), conf2)
	if err != nil {
		if isPasswordErr(err) {
			return 0, contracts.ErrPasswordProtectedPDF
		}
		return 0, fmt.Errorf("%w: не удалось прочитать PDF: %v", ErrConversionFailed, err)
	}
	// Any Encrypt dictionary means the file is password protected (even with
	// an empty user password, which is still an encrypted PDF).
	if pc.XRefTable != nil && pc.XRefTable.Encrypt != nil {
		return 0, contracts.ErrPasswordProtectedPDF
	}
	if err := pc.XRefTable.EnsurePageCount(); err != nil {
		return 0, fmt.Errorf("%w: не удалось определить число страниц: %v", ErrConversionFailed, err)
	}
	if pc.PageCount < 1 {
		return 0, fmt.Errorf("%w: PDF без страниц", ErrConversionFailed)
	}
	return pc.PageCount, nil
}

func isPasswordErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "password") || strings.Contains(s, "encrypted") || strings.Contains(s, "decrypt")
}

// InspectPDF returns page count and whether encryption is present. Used by tests/API.
func (s *Service) InspectPDF(ctx context.Context, data []byte) (int, bool, error) {
	conf := model.NewDefaultConfiguration()
	pc, err := pdfcpu.Read(ctx, bytes.NewReader(data), conf)
	if err != nil {
		if isPasswordErr(err) {
			return 0, true, nil
		}
		return 0, false, err
	}
	enc := pc.XRefTable != nil && pc.XRefTable.Encrypt != nil
	_ = pc.XRefTable.EnsurePageCount()
	return pc.PageCount, enc, nil
}

func (s *Service) officeToPDF(ctx context.Context, kind contracts.SourceKind, data []byte, names []string) ([]byte, error) {
	jobDir, err := os.MkdirTemp(s.WorkDir, "conv-job-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(jobDir)
	profile := filepath.Join(jobDir, "profile")
	outDir := filepath.Join(jobDir, "out")
	homeDir := filepath.Join(jobDir, "home")
	for _, d := range []string{profile, outDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// Disable macro execution and external link updates in the isolated profile.
	xcu := `<?xml version="1.0" encoding="UTF-8"?>
<oor:items xmlns:oor="http://openoffice.org/2001/registry" xmlns:xs="http://www.w3.org/2001/XMLSchema">
<item oor:path="/org.openoffice.Office.Common/Security/Scripting"><prop oor:name="MacroSecurityLevel" oor:op="fuse"><value>3</value></prop></item>
<item oor:path="/org.openoffice.Office.Common/Security/Scripting"><prop oor:name="DisableMacrosExecution" oor:op="fuse"><value>true</value></prop></item>
<item oor:path="/org.openoffice.Office.Common/Misc"><prop oor:name="UpdateDocMode" oor:op="fuse"><value>0</value></prop></item>
</oor:items>`
	if err := os.MkdirAll(filepath.Join(profile, "user"), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(profile, "user", "registrymodifications.xcu"), []byte(xcu), 0o600); err != nil {
		return nil, err
	}
	ext := "." + string(kind)
	if len(names) > 0 {
		ext = strings.ToLower(filepath.Ext(names[0]))
		if ext == "" {
			ext = "." + string(kind)
		}
	}
	inPath := filepath.Join(jobDir, "input"+ext)
	if err := os.WriteFile(inPath, data, 0o600); err != nil {
		return nil, err
	}

	cctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	args := []string{
		"-env:UserInstallation=file://" + filepath.ToSlash(profile),
		"--headless", "--invisible", "--norestore", "--nolockcheck",
		"--nodefault", "--nofirststartwizard",
		"--convert-to", "pdf:writer_pdf_Export",
		"--outdir", outDir,
		inPath,
	}
	cmd := exec.CommandContext(cctx, s.SofficePath, args...)
	cmd.Dir = jobDir
	cmd.Env = []string{
		"HOME=" + homeDir,
		"TMPDIR=" + jobDir,
		"PATH=" + os.Getenv("PATH"),
		"LC_ALL=C.UTF-8",
		"SAL_USE_VCLPLUGIN=svp",
		"FONTCONFIG_PATH=/etc/fonts",
	}
	configureProcessGroup(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{buf: &stdout, max: 4096}
	cmd.Stderr = &limitedWriter{buf: &stderr, max: 4096}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: не удалось запустить LibreOffice: %v", ErrConversionFailed, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var runErr error
	select {
	case runErr = <-done:
	case <-cctx.Done():
		killProcessGroup(cmd)
		<-done
		return nil, fmt.Errorf("%w: превышено время конвертации", ErrConversionFailed)
	}
	if runErr != nil {
		// LibreOffice may return 0 with an error message; also check output below.
		_ = runErr
	}
	entries, _ := os.ReadDir(outDir)
	var pdfPath string
	for _, e := range entries {
		if strings.EqualFold(filepath.Ext(e.Name()), ".pdf") {
			pdfPath = filepath.Join(outDir, e.Name())
			break
		}
	}
	if pdfPath == "" {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg == "" {
			msg = "конвертер не создал PDF"
		}
		return nil, fmt.Errorf("%w: %s", ErrConversionFailed, msg)
	}
	out, err := os.ReadFile(pdfPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConversionFailed, err)
	}
	return out, nil
}

type limitedWriter struct {
	buf *bytes.Buffer
	max int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.buf.Len() < w.max {
		remain := w.max - w.buf.Len()
		if len(p) > remain {
			w.buf.Write(p[:remain])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

const textPageWidthMM = 210.0
const textPageHeightMM = 297.0

func randID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// DebugJSON is a helper used by the HTTP layer for error payloads.
func DebugJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
