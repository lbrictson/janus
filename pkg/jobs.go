package pkg

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/project"
	"github.com/lbrictson/janus/ent/schema"
)

// jobSpec is everything a new job is made from, wherever the request to make it came from
type jobSpec struct {
	Name                      string
	Description               string
	Script                    string
	TimeoutSeconds            int
	CronSchedule              string
	ScheduleEnabled           bool
	ScheduleTimezone          string
	AllowConcurrentRuns       bool
	RequiresFileUpload        bool
	Arguments                 []schema.JobArgument
	NotifyOnStartChannelIDs   []int
	NotifyOnSuccessChannelIDs []int
	NotifyOnFailureChannelIDs []int
	// CreatedByAPI marks a job that was not made in the web UI
	CreatedByAPI bool
}

// jobInputError is a problem with the job somebody asked for, worded for them to read
type jobInputError struct {
	message string
}

func (e *jobInputError) Error() string {
	return e.message
}

// errJobVersionNotSaved is returned by createJob, along with the job, when the job was
// created but its first version could not be recorded
var errJobVersionNotSaved = errors.New("job was created but its first version could not be saved")

// defaultJobTimeoutSeconds is the timeout a job gets when none is asked for
const defaultJobTimeoutSeconds = 3600

// normalizeJobArgument checks one argument of a job being created or edited and fills in
// its type when none was given. A default value is used as is by schedules and webhooks,
// so it has to be a value a run would accept.
func normalizeJobArgument(arg schema.JobArgument) (schema.JobArgument, error) {
	if len(arg.AllowedValues) > 0 {
		if arg.DefaultValue == "" {
			return arg, fmt.Errorf("Default value is required for argument %s", arg.Name)
		}
		defaultValueValid := false
		for _, v := range arg.AllowedValues {
			if v == arg.DefaultValue {
				defaultValueValid = true
				break
			}
		}
		if !defaultValueValid {
			return arg, fmt.Errorf("Default value must be one of the allowed values for argument %s", arg.Name)
		}
	}
	if arg.Type == "" {
		arg.Type = "string"
	}
	if arg.DefaultValue != "" {
		if err := validateArgumentValue(arg, arg.DefaultValue); err != nil {
			return arg, fmt.Errorf("Default value is not valid. %s", err.Error())
		}
	}
	return arg, nil
}

// createJob is the one place a job is created: it checks the schedule, saves the job with
// its first version and starts its schedule. The arguments must already have been through
// normalizeJobArgument, and the caller has to have checked that the person may edit the
// project. A *jobInputError means the request itself was the problem.
func createJob(ctx context.Context, db *ent.Client, p *ent.Project, spec jobSpec, authorEmail string) (*ent.Job, error) {
	if spec.Name == "" {
		return nil, &jobInputError{"Job name is required"}
	}
	if spec.TimeoutSeconds == 0 {
		spec.TimeoutSeconds = defaultJobTimeoutSeconds
	}
	// The time zone is checked even while the schedule is off, so a bad one is never saved
	if err := validateScheduleTimezone(spec.ScheduleTimezone); err != nil {
		return nil, &jobInputError{"Error in schedule time zone: " + err.Error()}
	}
	nextRun := time.Now()
	if spec.ScheduleEnabled {
		for _, arg := range spec.Arguments {
			if arg.DefaultValue == "" {
				return nil, &jobInputError{"All arguments must have a default value when scheduling is enabled"}
			}
		}
		if spec.CronSchedule == "" {
			return nil, &jobInputError{"Cron schedule is required when schedule is enabled"}
		}
		schedule, err := parseJobSchedule(spec.CronSchedule, spec.ScheduleTimezone)
		if err != nil {
			slog.Error("error parsing cron schedule", "error", err)
			return nil, &jobInputError{"Error parsing cron schedule " + err.Error()}
		}
		nextRun = schedule.Next(time.Now())
	}
	taken, err := db.Job.Query().Where(job.NameEQ(spec.Name), job.HasProjectWith(project.IDEQ(p.ID))).Exist(ctx)
	if err != nil {
		return nil, err
	}
	if taken {
		return nil, &jobInputError{fmt.Sprintf("This project already has a job named %s", spec.Name)}
	}
	j, err := db.Job.Create().
		SetName(spec.Name).
		SetDescription(spec.Description).
		SetTimeoutSeconds(spec.TimeoutSeconds).
		SetCronSchedule(spec.CronSchedule).
		SetScheduleEnabled(spec.ScheduleEnabled).
		SetScheduleTimezone(spec.ScheduleTimezone).
		SetAllowConcurrentRuns(spec.AllowConcurrentRuns).
		SetArguments(spec.Arguments).
		SetRequiresFileUpload(spec.RequiresFileUpload).
		SetNotifyOnStartChannelIds(spec.NotifyOnStartChannelIDs).
		SetNotifyOnSuccessChannelIds(spec.NotifyOnSuccessChannelIDs).
		SetNotifyOnFailureChannelIds(spec.NotifyOnFailureChannelIDs).
		SetProject(p).
		SetScript(spec.Script).
		SetLastEditTime(time.Now()).
		SetLastRunTime(time.Now()).
		SetLastRunSuccess(true).
		SetNextCronRunTime(nextRun).
		SetCreatedByAPI(spec.CreatedByAPI).
		Save(ctx)
	if err != nil {
		slog.Error("failed to create job", "error", err, "project_id", p.ID, "job_name", spec.Name)
		return nil, err
	}
	slog.Info("job created successfully", "job_id", j.ID, "project_id", p.ID, "job_name", spec.Name)
	// Loaded with its project, like every job that is handed around
	j.Edges.Project = p
	if spec.ScheduleEnabled {
		addCronJob(db, j)
	}
	_, err = db.JobVersion.Create().
		SetJob(j).
		SetName(j.Name).
		SetDescription(j.Description).
		SetCronSchedule(j.CronSchedule).
		SetScheduleEnabled(j.ScheduleEnabled).
		SetScheduleTimezone(j.ScheduleTimezone).
		SetScript(j.Script).
		SetAllowConcurrentRuns(j.AllowConcurrentRuns).
		SetArguments(spec.Arguments).
		SetRequiresFileUpload(j.RequiresFileUpload).
		SetChangedByEmail(authorEmail).
		SetCreatedAt(time.Now()).
		Save(ctx)
	if err != nil {
		slog.Error("error creating job version", "error", err)
		return j, errJobVersionNotSaved
	}
	return j, nil
}
