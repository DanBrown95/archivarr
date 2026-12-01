package db

import (
	"context"
	"encoding/json"
	"strconv"
)

// Scheduler state keys. These live outside app.config because they're written by
// the scheduler, not the user: saving settings must not clobber them.
const (
	settingScanLastRun = "scheduler.scan_last_run_at"
	settingBackupState = "scheduler.backup_state"
)

// Scheduled-backup outcomes.
const (
	BackupOutcomeStarted  = "started"  // backup jobs were enqueued
	BackupOutcomeUpToDate = "upToDate" // a destination was connected but nothing was pending
	BackupOutcomeSkipped  = "skipped"  // nothing was enqueued; Reason says why
)

// BackupScheduleState records what the backup scheduler last did, so a restart
// neither repeats nor invents a run and the UI can show skipped runs.
type BackupScheduleState struct {
	// LastRunAt is the scheduled slot (unix seconds) most recently handled,
	// whatever its outcome.
	LastRunAt int64  `json:"lastRunAt,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// DestDriveID/DestLabel name the destination picked for a started run.
	DestDriveID int64   `json:"destDriveId,omitempty"`
	DestLabel   string  `json:"destLabel,omitempty"`
	JobIDs      []int64 `json:"jobIds,omitempty"`
	// LastStartedAt is the slot of the most recent run that actually enqueued
	// backups. It survives later skips, to surface "no backup in N days".
	LastStartedAt int64 `json:"lastStartedAt,omitempty"`
}

// GetBackupScheduleState loads the scheduler's last-run record (zero value if
// the scheduler has never run, or the stored value is unreadable).
func (d *DB) GetBackupScheduleState(ctx context.Context) (BackupScheduleState, error) {
	var s BackupScheduleState
	v, ok, err := d.GetSetting(ctx, settingBackupState)
	if err != nil || !ok || v == "" {
		return s, err
	}
	if err := json.Unmarshal([]byte(v), &s); err != nil {
		return BackupScheduleState{}, nil
	}
	return s, nil
}

// SaveBackupScheduleState persists the scheduler's last-run record.
func (d *DB) SaveBackupScheduleState(ctx context.Context, s BackupScheduleState) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return d.SetSetting(ctx, settingBackupState, string(b))
}

// ScanScheduleLastRun returns when the scheduler last enqueued automatic scans
// (unix seconds), or 0 if it never has.
func (d *DB) ScanScheduleLastRun(ctx context.Context) (int64, error) {
	v, ok, err := d.GetSetting(ctx, settingScanLastRun)
	if err != nil || !ok {
		return 0, err
	}
	ts, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, nil
	}
	return ts, nil
}

// SetScanScheduleLastRun records when the scheduler last enqueued automatic scans.
func (d *DB) SetScanScheduleLastRun(ctx context.Context, ts int64) error {
	return d.SetSetting(ctx, settingScanLastRun, strconv.FormatInt(ts, 10))
}
