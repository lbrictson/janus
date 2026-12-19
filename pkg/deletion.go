package pkg

import (
	"context"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/inboundwebhook"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/project"
	"github.com/lbrictson/janus/ent/secret"
)

// deleteJob removes a job along with the things that only exist for it: its cron
// schedule and its inbound webhooks. Run history and versions are removed by the database.
func deleteJob(ctx context.Context, db *ent.Client, j *ent.Job) error {
	removeCronJob(j)
	if _, err := db.InboundWebhook.Delete().Where(inboundwebhook.HasJobWith(job.IDEQ(j.ID))).Exec(ctx); err != nil {
		return err
	}
	return db.Job.DeleteOneID(j.ID).Exec(ctx)
}

// deleteProject removes a project, its jobs (see deleteJob) and its secrets
func deleteProject(ctx context.Context, db *ent.Client, projectID int) error {
	jobs, err := db.Job.Query().Where(job.HasProjectWith(project.IDEQ(projectID))).All(ctx)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if err := deleteJob(ctx, db, j); err != nil {
			return err
		}
	}
	if _, err := db.Secret.Delete().Where(secret.HasProjectWith(project.IDEQ(projectID))).Exec(ctx); err != nil {
		return err
	}
	return db.Project.DeleteOneID(projectID).Exec(ctx)
}
