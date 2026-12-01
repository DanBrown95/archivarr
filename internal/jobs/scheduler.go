package jobs

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/danbrown95/archivarr/internal/db"
)

// RunScheduler creates automatic work once a minute until ctx is cancelled:
// scans of every source on the configured interval, and backups at the
// configured time of day. It re-reads settings each tick so changes take effect
// promptly. When each kind last ran is stored in the DB, so a restart neither
// repeats nor skips ahead.
func (m *Manager) RunScheduler(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.schedulerTick(ctx)
		}
	}
}

func (m *Manager) schedulerTick(ctx context.Context) {
	settings, err := m.db.GetAppSettings(ctx)
	if err != nil {
		slog.Error("scheduler: load settings failed", "err", err)
		return
	}
	m.maybeScheduleScans(ctx, settings)
	m.maybeScheduleBackups(ctx, settings)
}

func (m *Manager) maybeScheduleScans(ctx context.Context, settings db.AppSettings) {
	if settings.ScanIntervalMinutes <= 0 {
		return
	}
	if paused, _, _ := m.db.AutomationPaused(ctx); paused {
		return
	}
	last, err := m.db.ScanScheduleLastRun(ctx)
	if err != nil {
		slog.Error("scheduler: read last scan run failed", "err", err)
		return
	}
	now := m.now()
	interval := time.Duration(settings.ScanIntervalMinutes) * time.Minute
	// A last run in the future means the clock moved backwards; treat it as due.
	if since := now.Sub(time.Unix(last, 0)); last != 0 && since >= 0 && since < interval {
		return
	}
	if err := m.db.SetScanScheduleLastRun(ctx, now.Unix()); err != nil {
		slog.Error("scheduler: record scan run failed", "err", err)
		return
	}

	ids, err := m.EnqueueSourceScans(ctx, settings.ScanHashOnScan, db.JobOriginAuto)
	if err != nil {
		slog.Error("scheduler: enqueue scans failed", "err", err)
		return
	}
	if len(ids) > 0 {
		slog.Info("scheduler: enqueued scheduled scans", "count", len(ids))
	}
}

func (m *Manager) maybeScheduleBackups(ctx context.Context, settings db.AppSettings) {
	prev, err := m.db.GetBackupScheduleState(ctx)
	if err != nil {
		slog.Error("scheduler: read backup state failed", "err", err)
		return
	}
	slot, ok := dueBackupSlot(m.now(), settings, prev.LastRunAt)
	if !ok {
		return
	}
	st := m.runScheduledBackup(ctx, slot.Unix(), prev)
	if err := m.db.SaveBackupScheduleState(ctx, st); err != nil {
		slog.Error("scheduler: record backup run failed", "err", err)
	}
	if st.Outcome == db.BackupOutcomeSkipped {
		slog.Info("scheduler: scheduled backup skipped", "reason", st.Reason)
	} else {
		slog.Info("scheduler: scheduled backup", "outcome", st.Outcome,
			"destination", st.DestLabel, "jobs", len(st.JobIDs))
	}
}

// runScheduledBackup handles one due slot. It enqueues an auto backup of every
// online source with pending files, all to the single connected destination with
// the most free space. Using one destination per run means two drives never
// receive copies of the same pending file. A full destination just stops, as a
// manual backup does; the next run or a manual backup continues.
func (m *Manager) runScheduledBackup(ctx context.Context, slot int64, prev db.BackupScheduleState) db.BackupScheduleState {
	st := db.BackupScheduleState{LastRunAt: slot, LastStartedAt: prev.LastStartedAt}
	skip := func(reason string) db.BackupScheduleState {
		st.Outcome, st.Reason = db.BackupOutcomeSkipped, reason
		return st
	}

	if paused, _, err := m.db.AutomationPaused(ctx); err == nil && paused {
		return skip("automation is paused")
	}
	active, err := m.db.HasActiveBackup(ctx)
	if err != nil {
		slog.Error("scheduler: check active backups failed", "err", err)
		return skip("could not check the job queue")
	}
	if active {
		return skip("a backup is already queued or running")
	}

	// Make sure online status reflects what's plugged in right now.
	if m.RefreshDrives != nil {
		m.RefreshDrives(ctx)
	}
	drives, err := m.db.ListDrives(ctx)
	if err != nil {
		slog.Error("scheduler: list drives failed", "err", err)
		return skip("could not list drives")
	}
	dest := pickDestination(drives)
	if dest == nil {
		return skip("no destination drive connected")
	}
	stats, err := m.db.PerSourceStats(ctx)
	if err != nil {
		slog.Error("scheduler: source stats failed", "err", err)
		return skip("could not count pending files")
	}
	pending := make(map[int64]int, len(stats))
	for _, s := range stats {
		pending[s.DriveID] = s.PendingFiles
	}

	st.DestDriveID, st.DestLabel = dest.ID, dest.Label
	var offline []string
	enqueueFailed := false
	for _, src := range drives {
		if src.Role != db.RoleSource || pending[src.ID] == 0 {
			continue
		}
		if !src.Online {
			offline = append(offline, src.Label)
			continue
		}
		params, _ := json.Marshal(BackupParams{SourceDriveID: src.ID, DestDriveID: dest.ID})
		ps := string(params)
		id, err := m.CreateAndEnqueue(ctx, TypeBackup, &ps, db.JobOriginAuto)
		if err != nil {
			slog.Error("scheduler: enqueue backup failed", "source", src.ID, "err", err)
			enqueueFailed = true
			continue
		}
		st.JobIDs = append(st.JobIDs, id)
	}

	offlineNote := ""
	if len(offline) > 0 {
		offlineNote = "source offline: " + strings.Join(offline, ", ")
	}
	switch {
	case len(st.JobIDs) > 0:
		st.Outcome, st.Reason, st.LastStartedAt = db.BackupOutcomeStarted, offlineNote, slot
	case offlineNote != "":
		return skip(offlineNote)
	case enqueueFailed:
		return skip("could not create backup jobs")
	default:
		st.Outcome = db.BackupOutcomeUpToDate
	}
	return st
}
