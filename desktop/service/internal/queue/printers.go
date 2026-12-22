package queue

import (
	"context"
	"sort"
	"strings"
	"time"

	"printsystem/contracts"
	"printsystem/desktop/service/internal/apperr"
	"printsystem/desktop/service/internal/serverclient"
	"printsystem/desktop/service/internal/store"
)

// RefreshPrinters enumerates only locally installed OS queues, snapshots their
// capabilities and pushes the result to the server. It never discovers network
// printers and never changes OS queue defaults.
func (e *Engine) RefreshPrinters(ctx context.Context) error {
	e.printerMu.Lock()
	defer e.printerMu.Unlock()
	return e.refreshPrintersLocked(ctx)
}

func (e *Engine) refreshPrintersLocked(ctx context.Context) error {
	infos, err := e.adapter.ListPrinters(ctx)
	if err != nil {
		return apperr.New(apperr.CodePrinterUnavailable, "Не удалось получить список принтеров ОС: "+safeErr(err))
	}
	e.opMu.Lock()
	existing, _ := e.store.ListPrinters()
	byKey := map[string]store.LocalPrinter{}
	for _, p := range existing {
		byKey[p.OSPrinterKey] = p
	}
	seen := map[string]bool{}
	now := time.Now().UTC()
	for _, info := range infos {
		seen[info.OSPrinterKey] = true
		p, ok := byKey[info.OSPrinterKey]
		if !ok {
			p = store.LocalPrinter{
				OSPrinterKey: info.OSPrinterKey, SystemName: info.SystemName,
				DisplayName: info.SystemName, DefaultName: info.SystemName, Published: false,
			}
		}
		if strings.TrimSpace(p.DisplayName) == "" {
			p.DisplayName = info.SystemName
		}
		if p.DefaultName == "" {
			p.DefaultName = info.SystemName
		}
		p.SystemName = info.SystemName
		p.Installed = true
		p.State = info.State
		p.LastSeenAt = now
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		caps, cerr := e.adapter.GetCapabilities(cctx, info.SystemName)
		cancel()
		if cerr != nil {
			p.LastError = "Не удалось получить возможности драйвера: " + safeErr(cerr)
			// Do not keep a stale snapshot: the queue cannot be validated or
			// published until fresh capabilities are read successfully.
			p.Capabilities = contracts.PrinterCapabilities{}
			p.CapabilityHash = ""
		} else {
			caps.Seal()
			p.Capabilities = caps
			p.CapabilityHash = caps.CapabilityHash
			p.LastError = ""
		}
		// Refresh state query for adapters whose list state is not reliable.
		if p.State == contracts.PrinterUnknown {
			sctx, scancel := context.WithTimeout(ctx, 6*time.Second)
			if st, serr := e.adapter.GetPrinterStatus(sctx, info.SystemName); serr == nil {
				p.State = st
			}
			scancel()
		}
		p.NeedsSync = true
		byKey[p.OSPrinterKey] = p
		_ = e.store.SavePrinter(p)
	}
	for key, p := range byKey {
		if seen[key] {
			continue
		}
		if p.Installed || !p.NeedsSync {
			p.Installed = false
			p.State = contracts.PrinterUnknown
			p.NeedsSync = true
			byKey[key] = p
			_ = e.store.SavePrinter(p)
		}
	}
	e.opMu.Unlock()
	// Push to server; failure keeps NeedsSync for later retry.
	_ = e.pushPrintersLocked(ctx)
	return nil
}

// pushPrintersLocked pushes local printer metadata/publication to the server.
// Caller must hold printerMu.
func (e *Engine) pushPrintersLocked(ctx context.Context) error {
	cfg, client, _, _, _ := e.snapshotConn()
	if !cfg.Enrolled() || client == nil {
		return nil
	}
	e.opMu.Lock()
	list, err := e.store.ListPrinters()
	e.opMu.Unlock()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		// Still send an empty full sync so removed queues are marked missing.
	}
	updates := make([]serverclient.PrinterUpdate, 0, len(list))
	for i := range list {
		p := &list[i]
		usable := p.LastError == "" && p.Capabilities.Usable()
		if p.CapabilityHash == "" && usable {
			p.Capabilities.Seal()
			p.CapabilityHash = p.Capabilities.CapabilityHash
			e.opMu.Lock()
			_ = e.store.SavePrinter(*p)
			e.opMu.Unlock()
		}
		state := string(p.State)
		if state == "" || state == "unknown" {
			state = string(contracts.PrinterUnknown)
		}
		// Keep the operator's local publication preference, but only publish
		// queues whose current capabilities are usable.
		published := p.Published && p.Installed && usable
		updates = append(updates, serverclient.PrinterUpdate{
			OSPrinterKey: p.OSPrinterKey, SystemName: p.SystemName, DisplayName: p.DisplayName,
			Published: published, Installed: p.Installed, OSState: state, Capabilities: p.Capabilities,
		})
	}
	pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	results, err := client.SyncPrinters(pctx, updates)
	cancel()
	if err != nil {
		e.setNetworkFailure(err)
		return err
	}
	resByKey := map[string]serverclient.PrinterSyncResult{}
	for _, r := range results {
		resByKey[r.OSPrinterKey] = r
	}
	e.opMu.Lock()
	for _, p := range list {
		if r, ok := resByKey[p.OSPrinterKey]; ok && r.PrinterID != "" {
			p.ServerID = r.PrinterID
			p.NeedsSync = false
		}
		_ = e.store.SavePrinter(p)
	}
	e.opMu.Unlock()
	return nil
}

func (e *Engine) pushPrintersIfNeeded(ctx context.Context) error {
	e.printerMu.Lock()
	defer e.printerMu.Unlock()
	e.opMu.Lock()
	list, err := e.store.ListPrinters()
	e.opMu.Unlock()
	if err != nil {
		return err
	}
	needed := false
	for _, p := range list {
		if p.NeedsSync {
			needed = true
			break
		}
	}
	if !needed {
		return nil
	}
	return e.pushPrintersLocked(ctx)
}

func (e *Engine) ListPrinters() ([]store.LocalPrinter, error) {
	list, err := e.store.ListPrinters()
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].SystemName == list[j].SystemName {
			return list[i].OSPrinterKey < list[j].OSPrinterKey
		}
		return list[i].SystemName < list[j].SystemName
	})
	return list, nil
}

func (e *Engine) findPrinterByKey(key string) (store.LocalPrinter, bool, error) {
	return e.store.GetPrinter(key)
}

// findLocalPrinterByServerID maps a server printer_id to the local OS queue.
func (e *Engine) findLocalPrinterByServerIDLocked(serverID string) (store.LocalPrinter, bool) {
	if serverID == "" {
		return store.LocalPrinter{}, false
	}
	list, _ := e.store.ListPrinters()
	for _, p := range list {
		if p.ServerID == serverID && p.Installed {
			return p, true
		}
	}
	return store.LocalPrinter{}, false
}

func (e *Engine) SetPrinterPublished(key string, published bool) ([]store.LocalPrinter, error) {
	e.printerMu.Lock()
	defer e.printerMu.Unlock()
	e.opMu.Lock()
	p, ok, err := e.store.GetPrinter(key)
	if err != nil {
		e.opMu.Unlock()
		return nil, err
	}
	if !ok {
		e.opMu.Unlock()
		return nil, apperr.New(apperr.CodeNotFound, "Принтер не найден")
	}
	if published && (p.LastError != "" || !p.Capabilities.Usable()) {
		e.opMu.Unlock()
		return nil, apperr.New(apperr.CodePrinterUnavailable, "Возможности драйвера принтера недоступны: публикация для Telegram запрещена. Обновите список принтеров или выберите другую очередь.")
	}
	p.Published = published
	p.NeedsSync = true
	if err := e.store.SavePrinter(p); err != nil {
		e.opMu.Unlock()
		return nil, err
	}
	e.opMu.Unlock()
	_ = e.pushPrintersLocked(context.Background())
	return e.ListPrinters()
}

func (e *Engine) RenamePrinter(key, displayName string) ([]store.LocalPrinter, error) {
	displayName = strings.TrimSpace(displayName)
	if displayName == "" {
		return nil, apperr.Validation("имя принтера не может быть пустым")
	}
	if len([]rune(displayName)) > 120 {
		return nil, apperr.Validation("имя принтера слишком длинное")
	}
	e.printerMu.Lock()
	defer e.printerMu.Unlock()
	e.opMu.Lock()
	p, ok, err := e.store.GetPrinter(key)
	if err != nil {
		e.opMu.Unlock()
		return nil, err
	}
	if !ok {
		e.opMu.Unlock()
		return nil, apperr.New(apperr.CodeNotFound, "Принтер не найден")
	}
	p.DisplayName = displayName
	p.NeedsSync = true
	if err := e.store.SavePrinter(p); err != nil {
		e.opMu.Unlock()
		return nil, err
	}
	e.opMu.Unlock()
	_ = e.pushPrintersLocked(context.Background())
	return e.ListPrinters()
}

// SelectablePrinters returns only installed + published local queues that have
// a server printer_id. Printer switching is restricted to this set.
func (e *Engine) selectablePrintersLocked() []store.LocalPrinter {
	list, _ := e.store.ListPrinters()
	out := make([]store.LocalPrinter, 0, len(list))
	for _, p := range list {
		if p.Installed && p.Published && p.ServerID != "" && p.LastError == "" && p.Capabilities.Usable() {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DisplayName < out[j].DisplayName })
	return out
}
