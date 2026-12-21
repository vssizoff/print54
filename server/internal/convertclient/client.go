// Package convertclient calls the internal converter service over HTTP.
package convertclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
)

type Client struct {
	Endpoint string
	HTTP     *http.Client
}

func New(endpoint string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Client{Endpoint: strings.TrimRight(endpoint, "/"), HTTP: &http.Client{Timeout: timeout}}
}

type Result struct {
	PDF       []byte
	PageCount int
	SHA256    string // hex without prefix
}

func (c *Client) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.Endpoint+"/healthz", nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("converter unhealthy: http %d", resp.StatusCode)
	}
	return nil
}

// Normalize sends source data to the converter and returns the normalized PDF.
func (c *Client) Normalize(ctx context.Context, kind contracts.SourceKind, files [][]byte, names []string, text string) (Result, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("kind", string(kind))
	if kind == contracts.KindText {
		_ = mw.WriteField("text", text)
	}
	for i, f := range files {
		name := "file"
		if i < len(names) && names[i] != "" {
			name = contracts.SanitizeFilename(names[i])
		}
		part, err := mw.CreateFormFile("files", name)
		if err != nil {
			return Result{}, err
		}
		if _, err := part.Write(f); err != nil {
			return Result{}, err
		}
	}
	if err := mw.Close(); err != nil {
		return Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint+"/v1/normalize", &body)
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return Result{}, apperr.New(apperr.CodeConversionFailed, "сервис конвертации недоступен", nil)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var er struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &er)
		switch er.Error.Code {
		case "PDF_PASSWORD_PROTECTED":
			return Result{}, apperr.New(apperr.CodePDFPassword, "PDF защищён паролем. Загрузите PDF без пароля.", nil)
		case "UNSUPPORTED_FILE":
			return Result{}, apperr.New(apperr.CodeUnsupportedFile, "Формат файла не поддерживается или файл повреждён.", nil)
		case "FILE_TOO_LARGE":
			return Result{}, apperr.New(apperr.CodeFileTooLarge, "Файл превышает лимит 20 МБ.", nil)
		default:
			return Result{}, apperr.New(apperr.CodeConversionFailed, "Не удалось преобразовать документ в PDF.", nil)
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 200<<20))
	if err != nil {
		return Result{}, err
	}
	pages, _ := strconv.Atoi(resp.Header.Get("X-Page-Count"))
	if pages < 1 {
		return Result{}, apperr.New(apperr.CodeConversionFailed, "Конвертер вернул PDF без страниц.", nil)
	}
	sha := strings.TrimPrefix(resp.Header.Get("X-PDF-SHA256"), "sha256:")
	return Result{PDF: data, PageCount: pages, SHA256: sha}, nil
}

var _ = errors.Is
