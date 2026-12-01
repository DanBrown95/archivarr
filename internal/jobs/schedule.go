package jobs

import (
	"fmt"
	"time"

	"github.com/danbrown95/archivarr/internal/db"
)

// backupGrace is how late a scheduled backup may still start. A slot missed by
// more than this (the server was down at the time) is skipped, not caught up:
// a backup shouldn't suddenly start mid-day because the container came back.
const backupGrace = 10 * time.Minute

// ParseBackupTime parses a 24-hour "HH:MM" time of day.
func ParseBackupTime(s string) (hour, minute int, err error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, 0, fmt.Errorf("backup time must be HH:MM (24-hour), got %q", s)
	}
	return t.Hour(), t.Minute(), nil
}

// ValidBackupDays reports whether days is a non-empty set of weekdays 0–6.
func ValidBackupDays(days []int) bool {
	if len(days) == 0 {
		return false
	}
	for _, d := range days {
		if d < 0 || d > 6 {
			return false
		}
	}
	return true
}

// backupSlot returns the scheduled slot nearest to now in the given direction:
// the latest slot at or before now (next=false), or the earliest slot strictly
// after now (next=true). ok is false if the schedule is off or invalid.
func backupSlot(now time.Time, s db.AppSettings, next bool) (time.Time, bool) {
	if !s.BackupScheduleEnabled || !ValidBackupDays(s.BackupDays) {
		return time.Time{}, false
	}
	hour, minute, err := ParseBackupTime(s.BackupTime)
	if err != nil {
		return time.Time{}, false
	}
	var onDay [7]bool
	for _, d := range s.BackupDays {
		onDay[d] = true
	}
	// Eight days covers a full week either side of today.
	for i := 0; i <= 7; i++ {
		offset := -i
		if next {
			offset = i
		}
		// time.Date normalizes the day overflow and DST gaps.
		slot := time.Date(now.Year(), now.Month(), now.Day()+offset, hour, minute, 0, 0, now.Location())
		if !onDay[slot.Weekday()] {
			continue
		}
		if next && slot.After(now) || !next && !slot.After(now) {
			return slot, true
		}
	}
	return time.Time{}, false
}

// NextBackupSlot returns when the next scheduled backup will run, if enabled.
func NextBackupSlot(now time.Time, s db.AppSettings) (time.Time, bool) {
	return backupSlot(now, s, true)
}

// dueBackupSlot returns the slot to run now, if one is due: the latest slot at or
// before now, not yet handled (after lastRun), and no more than backupGrace ago.
func dueBackupSlot(now time.Time, s db.AppSettings, lastRun int64) (time.Time, bool) {
	slot, ok := backupSlot(now, s, false)
	if !ok || slot.Unix() <= lastRun || now.Sub(slot) > backupGrace {
		return time.Time{}, false
	}
	return slot, true
}

// pickDestination returns the online destination with the most free space
// (lowest id on a tie), or nil if no destination is connected.
func pickDestination(drives []db.Drive) *db.Drive {
	var best *db.Drive
	var bestFree int64 = -1
	for i := range drives {
		d := &drives[i]
		if d.Role != db.RoleDestination || !d.Online {
			continue
		}
		var free int64
		if d.FreeBytes != nil {
			free = *d.FreeBytes
		}
		if free > bestFree || free == bestFree && d.ID < best.ID {
			best, bestFree = d, free
		}
	}
	return best
}
