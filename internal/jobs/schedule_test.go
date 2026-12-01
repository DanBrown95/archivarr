package jobs

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/danbrown95/archivarr/internal/db"
)

// Wed 2026-12-02 is a Wednesday (weekday 3).
var tz = time.FixedZone("TST", -6*3600)

func at(day, hour, minute int) time.Time {
	return time.Date(2026, 12, day, hour, minute, 0, 0, tz)
}

func schedule(hhmm string, days ...int) db.AppSettings {
	return db.AppSettings{BackupScheduleEnabled: true, BackupTime: hhmm, BackupDays: days}
}

func TestBackupSlots(t *testing.T) {
	daily := schedule("02:00", 0, 1, 2, 3, 4, 5, 6)
	monFri := schedule("02:00", 1, 5) // Mon 30 Nov, Fri 4 Dec

	cases := []struct {
		name     string
		now      time.Time
		s        db.AppSettings
		prev     time.Time
		next     time.Time
		disabled bool
	}{
		{name: "after today's slot", now: at(2, 9, 0), s: daily, prev: at(2, 2, 0), next: at(3, 2, 0)},
		{name: "before today's slot", now: at(2, 1, 0), s: daily, prev: at(1, 2, 0), next: at(2, 2, 0)},
		{name: "exactly on the slot", now: at(2, 2, 0), s: daily, prev: at(2, 2, 0), next: at(3, 2, 0)},
		{name: "weekday filter", now: at(2, 9, 0), s: monFri, prev: time.Date(2026, 11, 30, 2, 0, 0, 0, tz), next: at(4, 2, 0)},
		{name: "disabled", now: at(2, 9, 0), s: db.AppSettings{BackupTime: "02:00", BackupDays: []int{3}}, disabled: true},
		{name: "no days", now: at(2, 9, 0), s: schedule("02:00"), disabled: true},
		{name: "bad time", now: at(2, 9, 0), s: schedule("25:00", 3), disabled: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prev, okPrev := backupSlot(c.now, c.s, false)
			next, okNext := NextBackupSlot(c.now, c.s)
			if c.disabled {
				if okPrev || okNext {
					t.Fatalf("expected no slots, got prev=%v next=%v", prev, next)
				}
				return
			}
			if !okPrev || !prev.Equal(c.prev) {
				t.Errorf("prev = %v (%v), want %v", prev, okPrev, c.prev)
			}
			if !okNext || !next.Equal(c.next) {
				t.Errorf("next = %v (%v), want %v", next, okNext, c.next)
			}
		})
	}
}

func TestDueBackupSlot(t *testing.T) {
	s := schedule("02:00", 3)
	slot := at(2, 2, 0)

	if got, ok := dueBackupSlot(at(2, 2, 1), s, 0); !ok || !got.Equal(slot) {
		t.Fatalf("just after the slot: got %v %v, want due", got, ok)
	}
	if _, ok := dueBackupSlot(at(2, 2, 1), s, slot.Unix()); ok {
		t.Fatal("slot already handled must not run again")
	}
	if _, ok := dueBackupSlot(at(2, 2, 0).Add(backupGrace+time.Minute), s, 0); ok {
		t.Fatal("a slot missed by more than the grace period must be skipped, not caught up")
	}
	if _, ok := dueBackupSlot(at(2, 1, 59), s, 0); ok {
		t.Fatal("nothing is due before the slot")
	}
}

func i64(v int64) *int64 { return &v }

func TestPickDestination(t *testing.T) {
	drives := []db.Drive{
		{ID: 1, Role: db.RoleSource, Online: true, FreeBytes: i64(900)},
		{ID: 2, Role: db.RoleDestination, Online: false, FreeBytes: i64(800)},
		{ID: 3, Role: db.RoleDestination, Online: true, FreeBytes: i64(100)},
		{ID: 5, Role: db.RoleDestination, Online: true, FreeBytes: i64(300)},
		{ID: 4, Role: db.RoleDestination, Online: true, FreeBytes: i64(300)},
	}
	if got := pickDestination(drives); got == nil || got.ID != 4 {
		t.Fatalf("picked %+v, want the online destination with most free space (lowest id on tie: 4)", got)
	}
	if got := pickDestination(drives[:3]); got == nil || got.ID != 3 {
		t.Fatalf("picked %+v, want 3 (offline destinations and sources ignored)", got)
	}
	if got := pickDestination(drives[:2]); got != nil {
		t.Fatalf("picked %+v, want nil with no destination connected", got)
	}
}

// --- scheduler integration (real SQLite; workers not started, so jobs stay queued) ---

type schedFixture struct {
	m      *Manager
	d      *db.DB
	ctx    context.Context
	source *db.Drive
	now    time.Time
}

func newSchedFixture(t *testing.T) *schedFixture {
	t.Helper()
	m, d, ctx := newTestManager(t)
	f := &schedFixture{m: m, d: d, ctx: ctx, now: at(2, 2, 1)}
	m.now = func() time.Time { return f.now }

	root := t.TempDir()
	src, err := d.CreateDrive(ctx, db.CreateDriveInput{Label: "nas", Role: db.RoleSource, RootPath: &root})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateDrivePresence(ctx, src.ID, true, root, 1000, 500); err != nil {
		t.Fatal(err)
	}
	if _, err := d.InsertMediaItem(ctx, db.InsertMediaItemInput{SourceDriveID: &src.ID, RelPath: "a.mkv", Size: 10}); err != nil {
		t.Fatal(err)
	}
	f.source = src

	s := schedule("02:00", 3)
	if err := d.SaveAppSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *schedFixture) addDest(t *testing.T, label string, online bool, free int64) *db.Drive {
	t.Helper()
	marker := label + "-marker"
	dst, err := f.d.CreateDrive(f.ctx, db.CreateDriveInput{Label: label, Role: db.RoleDestination, MarkerID: &marker})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.d.UpdateDrivePresence(f.ctx, dst.ID, online, t.TempDir(), 1000, free); err != nil {
		t.Fatal(err)
	}
	return dst
}

func (f *schedFixture) tick(t *testing.T) db.BackupScheduleState {
	t.Helper()
	f.m.schedulerTick(f.ctx)
	st, err := f.d.GetBackupScheduleState(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestScheduledBackupPicksMostFreeDestination(t *testing.T) {
	f := newSchedFixture(t)
	f.addDest(t, "small", true, 100)
	big := f.addDest(t, "big", true, 900)
	f.addDest(t, "offline", false, 5000)

	st := f.tick(t)
	if st.Outcome != db.BackupOutcomeStarted || len(st.JobIDs) != 1 || st.DestDriveID != big.ID {
		t.Fatalf("state = %+v, want one job started to %q", st, big.Label)
	}
	if st.LastStartedAt != at(2, 2, 0).Unix() {
		t.Fatalf("LastStartedAt = %d, want the slot", st.LastStartedAt)
	}
	job, err := f.d.GetJob(f.ctx, st.JobIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	var p BackupParams
	if err := json.Unmarshal([]byte(*job.Params), &p); err != nil {
		t.Fatal(err)
	}
	if job.Type != TypeBackup || job.Origin != db.JobOriginAuto || p.SourceDriveID != f.source.ID || p.DestDriveID != big.ID {
		t.Fatalf("job = %+v params = %+v", job, p)
	}

	// Same slot on the next tick (or after a restart): nothing new.
	f.now = at(2, 2, 2)
	if again := f.tick(t); len(again.JobIDs) != 1 || again.JobIDs[0] != st.JobIDs[0] {
		t.Fatalf("slot ran twice: %+v", again)
	}
	if ids, _ := f.d.ListQueuedJobIDs(f.ctx); len(ids) != 1 {
		t.Fatalf("queued jobs = %v, want exactly 1", ids)
	}
}

func TestScheduledBackupSkips(t *testing.T) {
	t.Run("no destination connected", func(t *testing.T) {
		f := newSchedFixture(t)
		f.addDest(t, "offline", false, 900)
		st := f.tick(t)
		if st.Outcome != db.BackupOutcomeSkipped || st.Reason != "no destination drive connected" || len(st.JobIDs) != 0 {
			t.Fatalf("state = %+v", st)
		}
		if st.LastRunAt != at(2, 2, 0).Unix() {
			t.Fatal("a skipped slot must still be recorded as handled")
		}
	})

	t.Run("automation paused", func(t *testing.T) {
		f := newSchedFixture(t)
		f.addDest(t, "big", true, 900)
		if err := f.d.PauseAutomation(f.ctx, nil); err != nil {
			t.Fatal(err)
		}
		if st := f.tick(t); st.Outcome != db.BackupOutcomeSkipped || st.Reason != "automation is paused" {
			t.Fatalf("state = %+v", st)
		}
	})

	t.Run("backup already queued", func(t *testing.T) {
		f := newSchedFixture(t)
		f.addDest(t, "big", true, 900)
		first := f.tick(t) // Wednesday's job is never run (no workers)

		// A week later it's still queued: don't pile a second one on.
		f.now = at(9, 2, 1)
		st := f.tick(t)
		if st.Outcome != db.BackupOutcomeSkipped || st.Reason != "a backup is already queued or running" {
			t.Fatalf("state = %+v", st)
		}
		if st.LastStartedAt != first.LastStartedAt {
			t.Fatal("LastStartedAt must survive a skipped run")
		}
	})

	t.Run("nothing pending", func(t *testing.T) {
		f := newSchedFixture(t)
		f.addDest(t, "big", true, 900)
		if err := f.d.SetMediaItemPresent(f.ctx, 1, false); err != nil {
			t.Fatal(err)
		}
		if st := f.tick(t); st.Outcome != db.BackupOutcomeUpToDate || len(st.JobIDs) != 0 {
			t.Fatalf("state = %+v", st)
		}
	})

	t.Run("source offline", func(t *testing.T) {
		f := newSchedFixture(t)
		f.addDest(t, "big", true, 900)
		if err := f.d.UpdateDrivePresence(f.ctx, f.source.ID, false, "", 0, 0); err != nil {
			t.Fatal(err)
		}
		if st := f.tick(t); st.Outcome != db.BackupOutcomeSkipped || st.Reason != "source offline: nas" {
			t.Fatalf("state = %+v", st)
		}
	})

	t.Run("refreshes drives before picking", func(t *testing.T) {
		f := newSchedFixture(t)
		dst := f.addDest(t, "late", false, 900)
		f.m.RefreshDrives = func(ctx context.Context) {
			_ = f.d.UpdateDrivePresence(ctx, dst.ID, true, "/mnt/late", 1000, 900)
		}
		if st := f.tick(t); st.Outcome != db.BackupOutcomeStarted || st.DestDriveID != dst.ID {
			t.Fatalf("state = %+v", st)
		}
	})
}

// The scan interval survives a restart: a new Manager on the same DB doesn't
// rescan until the interval has elapsed.
func TestScheduledScanPersistsLastRun(t *testing.T) {
	f := newSchedFixture(t)
	s, _ := f.d.GetAppSettings(f.ctx)
	s.BackupScheduleEnabled = false
	s.ScanIntervalMinutes = 60
	if err := f.d.SaveAppSettings(f.ctx, s); err != nil {
		t.Fatal(err)
	}

	f.tick(t)
	if ids, _ := f.d.ListQueuedJobIDs(f.ctx); len(ids) != 1 {
		t.Fatalf("queued = %v, want 1 scan", ids)
	}

	// "Restart": a fresh Manager, 30 minutes later.
	restarted := NewManager(f.d, f.m.scan, f.m.backup, 1)
	restarted.now = func() time.Time { return f.now.Add(30 * time.Minute) }
	restarted.schedulerTick(f.ctx)
	if ids, _ := f.d.ListQueuedJobIDs(f.ctx); len(ids) != 1 {
		t.Fatalf("queued = %v: restart rescanned before the interval elapsed", ids)
	}

	restarted.now = func() time.Time { return f.now.Add(61 * time.Minute) }
	restarted.schedulerTick(f.ctx)
	if ids, _ := f.d.ListQueuedJobIDs(f.ctx); len(ids) != 2 {
		t.Fatalf("queued = %v, want a second scan once the interval elapsed", ids)
	}
}
