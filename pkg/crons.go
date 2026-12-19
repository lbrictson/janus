package pkg

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/jobhistory"
	"github.com/robfig/cron/v3"
)

var cronJobs map[int]cron.EntryID
var cronJobMapLock = &sync.Mutex{}
var cronService *cron.Cron

func init() {
	cronService = cron.New()
	cronJobs = make(map[int]cron.EntryID)
	cronService.Start()
}

func cronJobWrapper(db *ent.Client, j ent.Job) func() {
	return func() {
		// Get the job to make sure it hasn't been deleted
		freshJob, err := db.Job.Query().WithProject().Where(job.IDEQ(j.ID)).Only(context.Background())
		if ent.IsNotFound(err) {
			slog.Warn("scheduled job no longer exists, removing its schedule", "job_id", j.ID)
			removeCronJob(&j)
			return
		}
		if err != nil {
			slog.Error("failed to get job to run as cron, that is unexpected", "error", err)
			return
		}
		if !freshJob.ScheduleEnabled {
			slog.Warn("scheduled job has its schedule disabled, removing its schedule", "job_id", j.ID)
			removeCronJob(&j)
			return
		}
		historyItem, err := db.JobHistory.Create().SetJob(freshJob).
			SetProject(freshJob.Edges.Project).
			SetTrigger("Scheduler").
			SetStatus("running").
			SetCreatedAt(time.Now()).
			SetWasSuccessful(false).
			SetDurationMs(0).
			SetExitCode(0).
			SetTriggeredByEmail("SYSTEM").
			SetTriggeredByID(0).
			Save(context.Background())
		if err != nil {
			slog.Error("failed to create history item", "error", err)
			return
		}
		args := []JobRuntimeArg{}
		for _, x := range freshJob.Arguments {
			if x.DefaultValue == "" {
				slog.Warn("cron job was scheduled to run but had no default value for arguments, cancelled run", "job_id", freshJob.ID, "job_name", freshJob.Name)
				db.JobHistory.Update().Where(jobhistory.IDEQ(historyItem.ID)).SetStatus("failed").SetWasSuccessful(false).SetOutput("Job failed due to having one or more arguments without a default value").Save(context.Background())
				return
			}
			args = append(args, JobRuntimeArg{
				Name:      x.Name,
				Value:     x.DefaultValue,
				Sensitive: x.Sensitive,
			})
		}
		// Run the job
		c, _ := LoadConfig()
		slog.Info("executing scheduled run of job", "job_id", freshJob.ID, "job_name", freshJob.Name, "project_id", freshJob.Edges.Project.ID, "project_name", freshJob.Edges.Project.Name)
		runJob(db, freshJob, historyItem, args, nil, *c)
	}
}

// cronSpec is the schedule handed to the cron service: the job's cron expression read in
// its time zone. An empty time zone means the server's. An expression that already names
// its own time zone keeps it.
func cronSpec(schedule string, timezone string) string {
	schedule = strings.TrimSpace(schedule)
	if timezone == "" || strings.HasPrefix(schedule, "TZ=") || strings.HasPrefix(schedule, "CRON_TZ=") {
		return schedule
	}
	return "CRON_TZ=" + timezone + " " + schedule
}

// validateScheduleTimezone checks that a time zone is one the server knows, such as
// America/Chicago. An empty time zone is valid and means the server's.
func validateScheduleTimezone(timezone string) error {
	if timezone == "" {
		return nil
	}
	if _, err := time.LoadLocation(timezone); err != nil {
		return fmt.Errorf("%q is not a known time zone, use a name like America/Chicago or Europe/London", timezone)
	}
	return nil
}

// parseJobSchedule validates a cron expression and time zone together and returns the schedule
func parseJobSchedule(schedule string, timezone string) (cron.Schedule, error) {
	if err := validateScheduleTimezone(timezone); err != nil {
		return nil, err
	}
	return cron.ParseStandard(cronSpec(schedule, timezone))
}

// serverTimezone names the time zone schedules use when a job does not pick one,
// for example America/Chicago
func serverTimezone() string {
	serverTimezoneOnce.Do(func() {
		serverTimezoneName = localTimezoneName(time.Local, "/etc/localtime", time.Now())
	})
	return serverTimezoneName
}

var serverTimezoneOnce sync.Once
var serverTimezoneName string

// localTimezoneName works out what to call the server's own time zone. Go only knows it
// as "Local" unless the TZ environment variable named it, so the name is read from where
// the system's time zone file points, and failing that given as an offset such as UTC-06:00.
func localTimezoneName(local *time.Location, localtimePath string, now time.Time) string {
	if name := local.String(); name != "Local" && name != "" {
		return name
	}
	if target, err := filepath.EvalSymlinks(localtimePath); err == nil {
		const marker = "zoneinfo/"
		if i := strings.LastIndex(target, marker); i >= 0 {
			if name := target[i+len(marker):]; validateScheduleTimezone(name) == nil && name != "" {
				return name
			}
		}
	}
	_, offset := now.In(local).Zone()
	if offset == 0 {
		return "UTC"
	}
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	return fmt.Sprintf("UTC%s%02d:%02d", sign, offset/3600, (offset%3600)/60)
}

func addCronJob(db *ent.Client, j *ent.Job) {
	cronJobMapLock.Lock()
	defer cronJobMapLock.Unlock()
	// See if the job is already in the map
	entryID, ok := cronJobs[j.ID]
	if ok {
		// Remove it first so we can re-add it
		cronService.Remove(entryID)
		delete(cronJobs, j.ID)
	}
	slog.Info("adding cron job", "job_id", j.ID, "schedule", j.CronSchedule, "timezone", j.ScheduleTimezone)
	entry, err := cronService.AddFunc(cronSpec(j.CronSchedule, j.ScheduleTimezone), cronJobWrapper(db, *j))
	if err != nil {
		slog.Error("failed to add cron job", "error", err)
		return
	}
	//entries := cronService.Entries()
	//for _, e := range entries {
	//	slog.Info("CronEntry", "entry", e.ID, "next", e.Next, "prev", e.Prev, "schedule", e.Schedule)
	//
	//}
	cronJobs[j.ID] = entry
	slog.Info("added cron job", "job_id", j.ID)
}

func removeCronJob(j *ent.Job) {
	cronJobMapLock.Lock()
	defer cronJobMapLock.Unlock()
	entryID, ok := cronJobs[j.ID]
	if ok {
		cronService.Remove(entryID)
		delete(cronJobs, j.ID)
	}
}
