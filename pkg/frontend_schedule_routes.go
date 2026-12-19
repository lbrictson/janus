package pkg

import (
	"github.com/dustin/go-humanize"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"log/slog"
	"net/http"
	"sort"
	"time"
)

func renderSchedulePage(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		type ScheduledJob struct {
			JobName      string
			ProjectName  string
			ProjectID    int
			CronSchedule string
			Timezone     string
			NextRun      string
			JobID        int
			nextAt       time.Time
		}
		var scheduledJobs []ScheduledJob
		jobs, err := db.Job.Query().Where(job.ScheduleEnabledEQ(true)).WithProject().All(c.Request().Context())
		if err != nil {
			slog.Error("failed to get scheduled jobs", "error", err)
			return renderErrorPage(c, "Failed to get scheduled jobs", http.StatusInternalServerError)
		}
		for _, j := range jobs {
			next := ""
			var nextAt time.Time
			// Check if job is in the crons map
			cronJobMapLock.Lock()
			entryID, ok := cronJobs[j.ID]
			cronJobMapLock.Unlock()
			if !ok {
				continue
			} else {
				entry := cronService.Entry(entryID)
				nextAt = entry.Next
				next = humanize.Time(entry.Next)
			}
			timezone := j.ScheduleTimezone
			if timezone == "" {
				timezone = serverTimezone()
			}
			scheduledJobs = append(scheduledJobs, ScheduledJob{
				JobName:      j.Name,
				ProjectName:  j.Edges.Project.Name,
				ProjectID:    j.Edges.Project.ID,
				CronSchedule: j.CronSchedule,
				Timezone:     timezone,
				NextRun:      next,
				JobID:        j.ID,
				nextAt:       nextAt,
			})
		}
		// Soonest first, as the page says
		sort.SliceStable(scheduledJobs, func(a, b int) bool {
			return scheduledJobs[a].nextAt.Before(scheduledJobs[b].nextAt)
		})
		return c.Render(200, "scheduled-jobs", map[string]interface{}{
			"ScheduledJobs": scheduledJobs,
		})
	}
}
