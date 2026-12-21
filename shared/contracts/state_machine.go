package contracts

import (
	"fmt"
	"time"
)

var jobTransitions = map[JobStatus]map[JobStatus]bool{
	JobAwaitingConfiguration: {JobQueued: true, JobCancelled: true, JobExpired: true},
	JobQueued:                {JobReceived: true, JobCancelled: true, JobExpired: true},
	JobReceived:              {JobPrinting: true, JobDeletedOnPC: true, JobExpired: true},
	JobPrinting:              {JobCompleted: true, JobFailed: true},
	JobFailed:                {JobPrinting: true, JobDeletedOnPC: true, JobExpired: true},
	JobCompleted:             {},
	JobCancelled:             {},
	JobDeletedOnPC:           {},
	JobExpired:               {},
}

// CanTransitionJob reports whether a job state transition is allowed.
func CanTransitionJob(from, to JobStatus) bool {
	if from == to {
		return true
	}
	return jobTransitions[from][to]
}

// IsTerminalJobStatus reports whether the job is in a final state.
func IsTerminalJobStatus(s JobStatus) bool {
	switch s {
	case JobCompleted, JobCancelled, JobDeletedOnPC, JobExpired:
		return true
	}
	return false
}

// TransitionJob returns an error when the transition is forbidden.
func TransitionJob(from, to JobStatus) error {
	if !CanTransitionJob(from, to) {
		return fmt.Errorf("forbidden job transition %s -> %s", from, to)
	}
	return nil
}

var attemptTransitions = map[PrintAttemptStatus]map[PrintAttemptStatus]bool{
	AttemptStarting:   {AttemptSubmitted: true, AttemptProcessing: true, AttemptFailed: true, AttemptCancelled: true, AttemptUnknown: true},
	AttemptSubmitted:  {AttemptProcessing: true, AttemptCompleted: true, AttemptFailed: true, AttemptCancelled: true, AttemptUnknown: true},
	AttemptProcessing: {AttemptCompleted: true, AttemptFailed: true, AttemptCancelled: true, AttemptUnknown: true},
	AttemptUnknown:    {AttemptCompleted: true, AttemptFailed: true, AttemptCancelled: true, AttemptProcessing: true},
	AttemptCompleted:  {},
	AttemptFailed:     {},
	AttemptCancelled:  {},
}

func CanTransitionAttempt(from, to PrintAttemptStatus) bool {
	if from == to {
		return true
	}
	return attemptTransitions[from][to]
}

func IsTerminalAttemptStatus(s PrintAttemptStatus) bool {
	switch s {
	case AttemptCompleted, AttemptFailed, AttemptCancelled:
		return true
	}
	return false
}

// Lease helpers. Heartbeat every 15s, lease 45s by default.
const (
	DefaultHeartbeatInterval = 15 * time.Second
	DefaultConnectionLease   = 45 * time.Second
)

func ComputeLeaseUntil(now time.Time, lease time.Duration) time.Time {
	return now.Add(lease)
}

func IsLeaseActive(now time.Time, leaseUntil *time.Time) bool {
	return leaseUntil != nil && now.Before(*leaseUntil)
}

// CanTelegramEdit implements the server-side edit policy:
//   - user must be approved (checked separately)
//   - settings owner must be telegram
//   - job must be editable (awaiting_configuration, queued, received, failed)
//   - if the PC already received the job, its lease must still be active;
//     otherwise Telegram editing is frozen until the PC reconnects/reconciles.
func CanTelegramEdit(job Job, now time.Time, leaseUntil *time.Time) (bool, string) {
	if job.SettingsOwner != OwnerTelegram {
		return false, "CONTROL_ALREADY_TRANSFERRED"
	}
	if IsTerminalJobStatus(job.Status) {
		return false, "JOB_TERMINAL"
	}
	if job.Status == JobPrinting {
		return false, "JOB_TERMINAL"
	}
	if !now.Before(job.ExpiresAt) {
		return false, "JOB_EXPIRED"
	}
	if job.PCReceivedAt != nil && !IsLeaseActive(now, leaseUntil) {
		return false, "PC_UNAVAILABLE"
	}
	return true, ""
}

// CanPCClaimLocally decides if a PC may start local editing/claiming while
// offline: the job must be locally stored and the connection lease expired.
func CanPCClaimLocally(job Job, now time.Time, lastKnownLeaseUntil *time.Time) (bool, string) {
	if job.SettingsOwner == OwnerPC {
		return true, ""
	}
	if IsLeaseActive(now, lastKnownLeaseUntil) {
		return false, "LEASE_ACTIVE"
	}
	if job.PCReceivedAt == nil {
		return false, "JOB_NOT_RECEIVED"
	}
	if IsTerminalJobStatus(job.Status) || job.Status == JobPrinting {
		return false, "JOB_TERMINAL"
	}
	if !now.Before(job.ExpiresAt) {
		return false, "JOB_EXPIRED"
	}
	return true, ""
}
