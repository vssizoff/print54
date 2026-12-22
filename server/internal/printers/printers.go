// Package printers stores the last capability snapshot for each system printer
// queue and exposes only published printers to the Mini App.
package printers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
	"printsystem/server/internal/db"
)

type Service struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

func New(pool *pgxpool.Pool) *Service { return &Service{pool: pool, now: time.Now} }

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

func (s *Service) Sync(ctx context.Context, pcID string, updates []PrinterUpdate, now time.Time) ([]PrinterSyncResult, error) {
	// Normalize and validate snapshots before opening a transaction.
	for i := range updates {
		u := &updates[i]
		u.OSPrinterKey = strings.TrimSpace(u.OSPrinterKey)
		u.SystemName = strings.TrimSpace(u.SystemName)
		u.DisplayName = strings.TrimSpace(u.DisplayName)
		if u.OSPrinterKey == "" || u.SystemName == "" {
			return nil, apperr.New(apperr.CodeValidation, "у принтера отсутствует системный ключ или имя", nil)
		}
		if u.DisplayName == "" {
			u.DisplayName = u.SystemName
		}
		if len(u.DisplayName) > 120 || len(u.SystemName) > 120 {
			return nil, apperr.New(apperr.CodeValidation, "слишком длинное имя принтера", nil)
		}
		caps := u.Capabilities
		if caps.SchemaVersion == 0 {
			caps.SchemaVersion = contracts.CapabilitiesSchemaVersion
		}
		if caps.SchemaVersion != contracts.CapabilitiesSchemaVersion {
			return nil, apperr.New(apperr.CodeValidation, "неподдерживаемая версия схемы возможностей", nil)
		}
		provided := caps.CapabilityHash
		computed := contracts.ComputeCapabilitiesHash(caps)
		if provided != "" && provided != computed {
			return nil, apperr.New(apperr.CodeValidation, "capability_hash не соответствует снимку возможностей", nil)
		}
		caps.CapabilityHash = computed
		u.Capabilities = caps
		// Never expose a queue whose driver capabilities could not be read to
		// the Mini App, even if an old/other client requested publication.
		if !u.Capabilities.Usable() {
			u.Published = false
		}
	}

	var results []PrinterSyncResult
	err := db.RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		keys := make([]string, 0, len(updates))
		for _, u := range updates {
			keys = append(keys, u.OSPrinterKey)
			capsJSON, err := json.Marshal(u.Capabilities)
			if err != nil {
				return err
			}
			var id string
			err = tx.QueryRow(ctx, `INSERT INTO printers(id, pc_id, os_printer_key, system_name, display_name, published, installed, os_state,
				capabilities_schema_version, capabilities_hash, capabilities, last_seen_at, created_at, updated_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::jsonb,$12,$12,$12)
				ON CONFLICT (pc_id, os_printer_key) DO UPDATE SET
					system_name=EXCLUDED.system_name,
					display_name=EXCLUDED.display_name,
					published=EXCLUDED.published,
					installed=EXCLUDED.installed,
					os_state=EXCLUDED.os_state,
					capabilities_schema_version=EXCLUDED.capabilities_schema_version,
					capabilities_hash=EXCLUDED.capabilities_hash,
					capabilities=EXCLUDED.capabilities,
					last_seen_at=EXCLUDED.last_seen_at,
					updated_at=EXCLUDED.updated_at
				RETURNING id`,
				uuid.NewString(), pcID, u.OSPrinterKey, u.SystemName, u.DisplayName, u.Published, u.Installed, nullStr(u.OSState),
				u.Capabilities.SchemaVersion, u.Capabilities.CapabilityHash, string(capsJSON), now).Scan(&id)
			if err != nil {
				return err
			}
			results = append(results, PrinterSyncResult{
				OSPrinterKey: u.OSPrinterKey, PrinterID: id, Published: u.Published, Installed: u.Installed,
				CapabilitiesHash: u.Capabilities.CapabilityHash,
			})
		}
		// Queues absent from this full sync are marked missing, never deleted.
		if len(keys) == 0 {
			_, err := tx.Exec(ctx, `UPDATE printers SET installed=FALSE, updated_at=$2 WHERE pc_id=$1 AND installed=TRUE`, pcID, now)
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE printers SET installed=FALSE, updated_at=$2 WHERE pc_id=$1 AND installed=TRUE AND NOT (os_printer_key = ANY($3))`,
			pcID, now, keys)
		return err
	})
	return results, err
}

// PublishedPrinter is the Mini App view of a published queue.
type PublishedPrinter struct {
	PrinterID        string                        `json:"printer_id"`
	PrinterName      string                        `json:"printer_name"`
	SystemName       string                        `json:"system_name"`
	PCID             string                        `json:"pc_id"`
	PCName           string                        `json:"pc_name"`
	PCStatus         contracts.DeviceStatus        `json:"pc_status"`
	PrinterStatus    contracts.PrinterState        `json:"printer_status"`
	CapabilitiesHash string                        `json:"capabilities_hash"`
	Capabilities     contracts.PrinterCapabilities `json:"capabilities"`
	LastSeenAt       time.Time                     `json:"last_seen_at"`
}

func (s *Service) ListPublished(ctx context.Context, now time.Time) ([]PublishedPrinter, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.id, p.display_name, p.system_name, p.pc_id, n.display_name, n.status, n.lease_until, n.revoked_at,
		p.os_state, p.capabilities_hash, p.capabilities, p.last_seen_at
		FROM printers p JOIN print_nodes n ON n.id = p.pc_id
		WHERE p.published=TRUE AND p.installed=TRUE AND n.revoked_at IS NULL
		ORDER BY p.display_name, n.display_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PublishedPrinter
	for rows.Next() {
		var p PublishedPrinter
		var capsRaw []byte
		var nodeStatus string
		var leaseUntil, revoked *time.Time
		var osState *string
		if err := rows.Scan(&p.PrinterID, &p.PrinterName, &p.SystemName, &p.PCID, &p.PCName, &nodeStatus, &leaseUntil, &revoked,
			&osState, &p.CapabilitiesHash, &capsRaw, &p.LastSeenAt); err != nil {
			return nil, err
		}
		if revoked != nil {
			p.PCStatus = contracts.DeviceRevoked
		} else if leaseUntil != nil && now.Before(*leaseUntil) && nodeStatus == "online" {
			p.PCStatus = contracts.DeviceOnline
		} else {
			p.PCStatus = contracts.DeviceOffline
		}
		p.PrinterStatus = normalizeOSState(osState)
		_ = json.Unmarshal(capsRaw, &p.Capabilities)
		if !p.Capabilities.Usable() {
			continue
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func normalizeOSState(s *string) contracts.PrinterState {
	if s == nil {
		return contracts.PrinterUnknown
	}
	switch strings.ToLower(strings.TrimSpace(*s)) {
	case "ready", "idle":
		return contracts.PrinterReady
	case "busy", "processing":
		return contracts.PrinterBusy
	case "offline":
		return contracts.PrinterOffline
	case "stopped", "disabled", "paused":
		return contracts.PrinterStopped
	case "error":
		return contracts.PrinterError
	}
	return contracts.PrinterUnknown
}

const printerCols = `id, pc_id, os_printer_key, system_name, display_name, published, installed, os_state,
	capabilities_schema_version, capabilities_hash, capabilities, last_seen_at, created_at, updated_at`

func scanPrinter(row pgx.Row) (contracts.Printer, error) {
	var p contracts.Printer
	var osState *string
	var capsRaw []byte
	err := row.Scan(&p.ID, &p.PCID, &p.OSPrinterKey, &p.SystemName, &p.DisplayName, &p.Published, &p.Installed, &osState,
		&p.CapabilitiesSchema, &p.CapabilitiesHash, &capsRaw, &p.LastSeenAt, &p.CreatedAt, &p.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, apperr.New(apperr.CodeNotFound, "принтер не найден", nil)
	}
	if err != nil {
		return p, err
	}
	if osState != nil {
		p.OSState = *osState
	}
	_ = json.Unmarshal(capsRaw, &p.Capabilities)
	return p, nil
}

func (s *Service) Get(ctx context.Context, q db.Q, id string) (contracts.Printer, error) {
	if q == nil {
		q = s.pool
	}
	return scanPrinter(q.QueryRow(ctx, `SELECT `+printerCols+` FROM printers WHERE id=$1`, id))
}

func (s *Service) ListByPC(ctx context.Context, pcID string) ([]contracts.Printer, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+printerCols+` FROM printers WHERE pc_id=$1 ORDER BY display_name`, pcID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.Printer
	for rows.Next() {
		p, err := scanPrinter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Service) ListAll(ctx context.Context) ([]contracts.Printer, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+printerCols+` FROM printers ORDER BY pc_id, display_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.Printer
	for rows.Next() {
		p, err := scanPrinter(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListAllByPCs maps pc_id to printers for admin listing.
func (s *Service) MapByPC(ctx context.Context, pcIDs []string) (map[string][]contracts.Printer, error) {
	out := map[string][]contracts.Printer{}
	if len(pcIDs) == 0 {
		return out, nil
	}
	all, err := s.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, id := range pcIDs {
		want[id] = true
	}
	for _, p := range all {
		if want[p.PCID] {
			out[p.PCID] = append(out[p.PCID], p)
		}
	}
	return out, nil
}

func nullStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
