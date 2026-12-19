package pkg

import (
	"context"
	"log/slog"
	"time"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/jobhistory"
)

// staleRunGrace gives a run that hit its timeout time to record its own result
// before the stale job cleaner closes it out
const staleRunGrace = 1 * time.Minute

// FailInterruptedRuns closes out runs that were still in progress when the server last stopped.
// Jobs run inside the server process, so nothing can still be running when it starts.
func FailInterruptedRuns(ctx context.Context, db *ent.Client) error {
	interrupted, err := db.JobHistory.Query().Where(jobhistory.StatusEQ("running")).All(ctx)
	if err != nil {
		return err
	}
	for _, h := range interrupted {
		slog.Warn("marking run as failed because the server restarted while it was running", "history_id", h.ID)
		_, err := db.JobHistory.UpdateOne(h).
			SetStatus("failed").
			SetOutput(h.Output + "\n\nJob failed because the server restarted while it was running").
			SetWasSuccessful(false).
			SetExitCode(1).
			Save(ctx)
		if err != nil {
			return err
		}
	}
	return nil
}

func RunStaleJobCleaner(db *ent.Client) {
	// Get all jobs that are running
	for {
		runningJobs, err := db.JobHistory.Query().WithJob().Where(jobhistory.StatusEQ("running")).All(context.Background())
		if err != nil {
			slog.Error("failed to get running jobs", "error", err)
			time.Sleep(5 * time.Second)
			continue
		}
		for _, job := range runningJobs {
			if job.Edges.Job == nil {
				continue
			}
			expires := job.CreatedAt.Add(time.Duration(job.Edges.Job.TimeoutSeconds) * time.Second).Add(staleRunGrace)
			// If the job has been running for more than the timeout, mark it as failed
			if time.Now().After(expires) {
				slog.Warn("marking job as failed due to timeout", "job_id", job.ID)
				o := job.Output
				o = o + "\n\nJob failed due to timeout"
				_, updateErr := db.JobHistory.UpdateOne(job).SetStatus("failed").
					SetOutput(o).
					SetWasSuccessful(false).
					Save(context.Background())
				if updateErr != nil {
					slog.Error("failed to update job status", "error", updateErr)
				}
				totalJobFailures.Inc()
			}
		}
		time.Sleep(5 * time.Second)
	}
}

func RunJobCleaner(db *ent.Client) {
	for {
		c, err := db.DataConfig.Query().First(context.Background())
		if err != nil {
			slog.Error("failed to get data config", "error", err)
			time.Sleep(1 * time.Hour)
			continue
		}
		// A retention of zero or less would delete every run, including ones still in progress
		if c.DaysToKeep < 1 {
			slog.Warn("job history retention is not a positive number of days, skipping cleanup", "days_to_keep", c.DaysToKeep)
			time.Sleep(1 * time.Hour)
			continue
		}
		// Get all jobs histories that are older than the configured number of days
		expirationTime := time.Now().Add(-time.Duration(c.DaysToKeep) * 24 * time.Hour)
		oldJobs, err := db.JobHistory.Query().Where(jobhistory.CreatedAtLT(expirationTime)).All(context.Background())
		if err != nil {
			slog.Error("failed to get old jobs", "error", err)
			time.Sleep(1 * time.Hour)
			continue
		}
		for _, job := range oldJobs {
			err = db.JobHistory.DeleteOne(job).Exec(context.Background())
			if err != nil {
				slog.Error("failed to delete job", "error", err)
			}
		}
		time.Sleep(1 * time.Hour)
	}
}
