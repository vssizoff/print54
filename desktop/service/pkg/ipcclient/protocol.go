// Package ipcclient implements the local JSON IPC protocol between the
// desktop GUI and the Print Service. Transport is a Unix domain socket on
// Linux and a Named Pipe on Windows; no local TCP port is ever opened.
package ipcclient

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

type Request struct {
	ID     int64           `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type Error struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

type Response struct {
	ID     int64           `json:"id,omitempty"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

type RemoteError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *RemoteError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

func ErrorCode(err error) string {
	if re, ok := err.(*RemoteError); ok {
		return re.Code
	}
	return ""
}

func ErrorDetails(err error) map[string]any {
	if re, ok := err.(*RemoteError); ok {
		return re.Details
	}
	return nil
}

type Client struct {
	Path    string
	Timeout time.Duration
}

func New(path string) *Client {
	return &Client{Path: path, Timeout: 45 * time.Second}
}

func (c *Client) Call(method string, params any, out any) error {
	return c.CallContext(context.Background(), method, params, out)
}

func (c *Client) CallContext(ctx context.Context, method string, params any, out any) error {
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		raw = b
	}
	req := Request{ID: time.Now().UnixNano(), Method: method, Params: raw}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn, err := dial(c.Path, timeout)
	if err != nil {
		return fmt.Errorf("Локальная служба печати недоступна: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(deadline)
	enc := json.NewEncoder(conn)
	if err := enc.Encode(req); err != nil {
		return fmt.Errorf("отправка IPC-запроса: %w", err)
	}
	var resp Response
	dec := json.NewDecoder(conn)
	if err := dec.Decode(&resp); err != nil {
		return fmt.Errorf("чтение IPC-ответа: %w", err)
	}
	if !resp.OK {
		if resp.Error == nil {
			return &RemoteError{Code: "INTERNAL_ERROR", Message: "служба вернула ошибку без описания"}
		}
		return &RemoteError{Code: resp.Error.Code, Message: resp.Error.Message, Details: resp.Error.Details}
	}
	if out != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("декодирование IPC-ответа: %w", err)
		}
	}
	return nil
}
