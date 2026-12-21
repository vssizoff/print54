// Package serverclient is the typed HTTP/WebSocket client used by the PC print
// service. Credentials are only sent in headers, never in URL query strings.
package serverclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"

	"printsystem/contracts"
)

type APIError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return e.Message + " (" + e.Code + ")"
	}
	return e.Message
}

func IsCode(err error, code string) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == code
}

type Client struct {
	BaseURL    string
	PCID       string
	Credential string
	HTTP       *http.Client
}

func New(baseURL, pcID, credential string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"), PCID: pcID, Credential: credential,
		HTTP: &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) SetCredentials(pcID, credential string) {
	c.PCID, c.Credential = pcID, credential
}

func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "print54-service/1.0")
	if c.PCID != "" && c.Credential != "" {
		req.Header.Set("X-PC-ID", c.PCID)
		req.Header.Set("X-PC-Credential", c.Credential)
	}
	return req, nil
}

func decodeAPIError(resp *http.Response, data []byte) error {
	var eb struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(data, &eb)
	if eb.Error.Code == "" {
		return &APIError{Status: resp.StatusCode, Code: "HTTP_" + fmt.Sprint(resp.StatusCode), Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	return &APIError{Status: resp.StatusCode, Code: eb.Error.Code, Message: eb.Error.Message, Details: eb.Error.Details}
}

func (c *Client) doJSON(ctx context.Context, method, path string, body, out any) error {
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return decodeAPIError(resp, data)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("decode response %s %s: %w", method, path, err)
		}
	}
	return nil
}

type EnrollRequest struct {
	Token        string `json:"token"`
	Platform     string `json:"platform"`
	Hostname     string `json:"hostname"`
	OSRelease    string `json:"os_release"`
	AgentVersion string `json:"agent_version"`
	Credential   string `json:"credential,omitempty"`
	DisplayName  string `json:"display_name,omitempty"`
}

type EnrollResponse struct {
	PCID              string    `json:"pc_id"`
	Credential        string    `json:"credential,omitempty"`
	ServerTime        time.Time `json:"server_time"`
	HeartbeatInterval string    `json:"heartbeat_interval"`
	ConnectionLease   string    `json:"connection_lease"`
	LeaseUntil        time.Time `json:"lease_until"`
	SyncCursor        int64     `json:"sync_cursor"`
}

func (c *Client) Enroll(ctx context.Context, req EnrollRequest) (EnrollResponse, error) {
	var out EnrollResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/device/enroll", req, &out)
	return out, err
}

type HeartbeatRequest struct {
	AgentVersion    string    `json:"agent_version"`
	OSRelease       string    `json:"os_release"`
	LocalSyncCursor int64     `json:"local_sync_cursor"`
	ServiceStatus   string    `json:"service_status"`
	ClientTime      time.Time `json:"client_time"`
}

type HeartbeatResponse struct {
	ServerTime        time.Time      `json:"server_time"`
	LeaseUntil        time.Time      `json:"lease_until"`
	HeartbeatInterval string         `json:"heartbeat_interval"`
	ConnectionLease   string         `json:"connection_lease"`
	Flags             map[string]any `json:"flags"`
}

func (c *Client) Heartbeat(ctx context.Context, req HeartbeatRequest) (HeartbeatResponse, error) {
	var out HeartbeatResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/device/heartbeat", req, &out)
	return out, err
}

type SyncResponse struct {
	ServerTime time.Time               `json:"server_time"`
	Cursor     int64                   `json:"cursor"`
	Events     []contracts.DeviceEvent `json:"events"`
	Jobs       []contracts.Job         `json:"jobs"`
}

func (c *Client) Sync(ctx context.Context, cursor int64) (SyncResponse, error) {
	var out SyncResponse
	err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/api/v1/device/sync?cursor=%d", cursor), nil, &out)
	return out, err
}

func (c *Client) GetJob(ctx context.Context, jobID string) (contracts.Job, error) {
	var out contracts.Job
	err := c.doJSON(ctx, http.MethodGet, "/api/v1/device/jobs/"+url.PathEscape(jobID), nil, &out)
	return out, err
}

// DownloadContent streams the normalized PDF with a bounded size and returns
// the body together with the advertised checksum header.
func (c *Client) DownloadContent(ctx context.Context, jobID string) ([]byte, string, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/device/jobs/"+url.PathEscape(jobID)+"/content", nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "application/pdf")
	client := *c.HTTP
	client.Timeout = 120 * time.Second
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return nil, "", decodeAPIError(resp, data)
	}
	const maxPDF = 64 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPDF+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxPDF {
		return nil, "", errors.New("PDF превышает допустимый размер")
	}
	return data, resp.Header.Get("X-PDF-SHA256"), nil
}

func (c *Client) MarkReceived(ctx context.Context, jobID string, body map[string]any) (contracts.Job, error) {
	var out contracts.Job
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/device/jobs/"+url.PathEscape(jobID)+"/received", body, &out)
	return out, err
}

func (c *Client) Claim(ctx context.Context, jobID string, body map[string]any) (contracts.Job, error) {
	var out contracts.Job
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/device/jobs/"+url.PathEscape(jobID)+"/claim", body, &out)
	return out, err
}

func (c *Client) UpdateSettings(ctx context.Context, jobID string, body map[string]any) (contracts.Job, error) {
	var out contracts.Job
	err := c.doJSON(ctx, http.MethodPut, "/api/v1/device/jobs/"+url.PathEscape(jobID)+"/settings", body, &out)
	return out, err
}

type AttemptResponse struct {
	Attempt contracts.PrintAttempt `json:"attempt"`
	Job     contracts.Job          `json:"job"`
}

func (c *Client) CreateAttempt(ctx context.Context, jobID, idempotencyKey string) (AttemptResponse, error) {
	var out AttemptResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/device/jobs/"+url.PathEscape(jobID)+"/attempts", map[string]any{"idempotency_key": idempotencyKey}, &out)
	return out, err
}

func (c *Client) PatchAttempt(ctx context.Context, jobID, attemptID string, patch map[string]any) (AttemptResponse, error) {
	var out AttemptResponse
	err := c.doJSON(ctx, http.MethodPatch, "/api/v1/device/jobs/"+url.PathEscape(jobID)+"/attempts/"+url.PathEscape(attemptID), patch, &out)
	return out, err
}

func (c *Client) DeleteJob(ctx context.Context, jobID string) (contracts.Job, error) {
	var out contracts.Job
	err := c.doJSON(ctx, http.MethodDelete, "/api/v1/device/jobs/"+url.PathEscape(jobID), nil, &out)
	return out, err
}

type BatchResult struct {
	EventID   string         `json:"event_id"`
	Status    string         `json:"status"`
	Code      string         `json:"code,omitempty"`
	Message   string         `json:"message,omitempty"`
	Job       *contracts.Job `json:"job,omitempty"`
	Conflict  map[string]any `json:"conflict,omitempty"`
	AttemptID string         `json:"attempt_id,omitempty"`
}

type BatchResponse struct {
	Results []BatchResult `json:"results"`
}

func (c *Client) SendEvents(ctx context.Context, events []contracts.LocalOutboxEvent) (BatchResponse, error) {
	var out BatchResponse
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/device/events/batch", map[string]any{"events": events}, &out)
	return out, err
}

type PrinterUpdate struct {
	OSPrinterKey string                        `json:"os_printer_key"`
	SystemName   string                        `json:"system_name"`
	DisplayName  string                        `json:"display_name"`
	Published    bool                          `json:"published"`
	Installed    bool                          `json:"installed"`
	OSState      string                        `json:"os_state"`
	Capabilities contracts.PrinterCapabilities `json:"capabilities"`
}

type PrinterSyncResult struct {
	OSPrinterKey     string `json:"os_printer_key"`
	PrinterID        string `json:"printer_id"`
	Published        bool   `json:"published"`
	Installed        bool   `json:"installed"`
	CapabilitiesHash string `json:"capabilities_hash"`
}

func (c *Client) SyncPrinters(ctx context.Context, updates []PrinterUpdate) ([]PrinterSyncResult, error) {
	var out struct {
		Printers []PrinterSyncResult `json:"printers"`
	}
	if updates == nil {
		updates = []PrinterUpdate{}
	}
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/device/printers/sync", map[string]any{"printers": updates}, &out)
	return out.Printers, err
}

// ConnectWS opens the authenticated WebSocket transport. Headers carry the
// device credential so it never appears in access logs.
func (c *Client) ConnectWS(ctx context.Context) (*websocket.Conn, error) {
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return nil, fmt.Errorf("неподдерживаемая схема URL сервера: %s", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/v1/device/ws"
	headers := http.Header{}
	headers.Set("X-PC-ID", c.PCID)
	headers.Set("X-PC-Credential", c.Credential)
	conn, _, err := websocket.Dial(ctx, u.String(), &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(64 << 10)
	return conn, nil
}
