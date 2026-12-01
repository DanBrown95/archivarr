package api

import (
	"net/http"
	"time"

	"github.com/danbrown95/archivarr/internal/jobs"
)

// backupScheduleDTO is the scheduled-backup status: the configured schedule,
// when it runs next, and what its last run did (including skipped runs).
type backupScheduleDTO struct {
	Enabled bool   `json:"enabled"`
	Time    string `json:"time"`
	Days    []int  `json:"days"`
	// Timezone is the server's zone abbreviation (from the container's TZ), the
	// zone that Time is interpreted in.
	Timezone      string  `json:"timezone"`
	NextRunAt     *string `json:"nextRunAt"`
	LastRunAt     *string `json:"lastRunAt"`
	LastOutcome   string  `json:"lastOutcome,omitempty"`
	LastReason    string  `json:"lastReason,omitempty"`
	LastDestLabel string  `json:"lastDestLabel,omitempty"`
	LastJobIDs    []int64 `json:"lastJobIds"`
	LastStartedAt *string `json:"lastStartedAt"`
}

func (s *server) backupSchedule(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.db.GetAppSettings(r.Context())
	if err != nil {
		s.serverError(w, r, "internal error", err)
		return
	}
	st, err := s.db.GetBackupScheduleState(r.Context())
	if err != nil {
		s.serverError(w, r, "internal error", err)
		return
	}

	now := time.Now()
	zone, _ := now.Zone()
	dto := backupScheduleDTO{
		Enabled:       cfg.BackupScheduleEnabled,
		Time:          cfg.BackupTime,
		Days:          cfg.BackupDays,
		Timezone:      zone,
		LastRunAt:     unixToRFC3339(st.LastRunAt),
		LastOutcome:   st.Outcome,
		LastReason:    st.Reason,
		LastDestLabel: st.DestLabel,
		LastJobIDs:    st.JobIDs,
		LastStartedAt: unixToRFC3339(st.LastStartedAt),
	}
	if dto.LastJobIDs == nil {
		dto.LastJobIDs = []int64{}
	}
	if next, ok := jobs.NextBackupSlot(now, cfg); ok {
		n := next.UTC().Format(time.RFC3339)
		dto.NextRunAt = &n
	}
	writeJSON(w, http.StatusOK, dto)
}

// unixToRFC3339 formats a unix-seconds timestamp, treating 0 as unset.
func unixToRFC3339(ts int64) *string {
	if ts == 0 {
		return nil
	}
	return unixPtrToRFC3339(&ts)
}
