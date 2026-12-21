// Package adapter defines the platform printer adapter contract shared by the
// Linux CUPS implementation and the (compile-verified) Windows implementation.
package adapter

import (
	"context"

	"printsystem/contracts"
)

type PrinterInfo struct {
	OSPrinterKey string
	SystemName   string
	Description  string
	State        contracts.PrinterState
}

type Submission struct {
	PDFPath           string
	JobID             string
	AttemptID         string
	PrinterSystemName string
	Settings          contracts.PrintSettings
	PageCount         int
	Title             string
	IdempotencyKey    string
}

// JobState values are normalized from the OS spooler.
type JobState string

const (
	JobQueued     JobState = "queued"
	JobProcessing JobState = "processing"
	JobCompleted  JobState = "completed"
	JobFailed     JobState = "failed"
	JobCancelled  JobState = "cancelled"
	JobUnknown    JobState = "unknown"
)

type JobStatus struct {
	State   JobState
	Raw     map[string]any
	Message string
}

type PrinterAdapter interface {
	Name() string
	ListPrinters(ctx context.Context) ([]PrinterInfo, error)
	GetCapabilities(ctx context.Context, systemName string) (contracts.PrinterCapabilities, error)
	GetPrinterStatus(ctx context.Context, systemName string) (contracts.PrinterState, error)
	Submit(ctx context.Context, sub Submission) (osJobID string, err error)
	GetJobStatus(ctx context.Context, systemName, osJobID string) (JobStatus, error)
	Cancel(ctx context.Context, systemName, osJobID string) error
}
