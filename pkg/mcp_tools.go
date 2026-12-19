package pkg

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/jobhistory"
	"github.com/lbrictson/janus/ent/project"
	"github.com/lbrictson/janus/ent/projectuser"
	"github.com/lbrictson/janus/ent/schema"
	"github.com/lbrictson/janus/ent/user"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tools of the MCP endpoint. They follow the rules of the web UI and the REST API:
// a caller reaches a project's jobs and runs only as a member of the project, any member
// may start and cancel runs, and creating, changing or deleting a job takes the edit permission.
// Something the caller may not see is reported as not found, so ids cannot be probed.
// A tool that changes something writes to the audit log.

const (
	triggerMCP = "MCP"
	// mcpMaxWaitSeconds keeps a tool call that waits for a run shorter than the idle
	// timeouts reverse proxies commonly apply
	mcpMaxWaitSeconds        = 45
	mcpDefaultRunWaitSeconds = 15
	// mcpMaxOutputBytes is how much of a run's output a tool returns, taken from the end.
	// Output is read by a model, a few megabytes of log would crowd out everything else.
	mcpMaxOutputBytes = 100_000
)

type mcpTools struct {
	db     *ent.Client
	config Config
	caller mcpCaller
}

func addMCPTools(server *mcp.Server, t *mcpTools) {
	notDestructive := false
	readOnly := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true}
	}
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_projects",
		Description: "List the projects you are a member of. Jobs live in projects. can_edit says whether you may create and delete jobs in a project.",
		Annotations: readOnly("List projects"),
	}, t.listProjects)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_jobs",
		Description: "List the jobs in a project, with the arguments each one takes.",
		Annotations: readOnly("List jobs"),
	}, t.listJobs)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_job",
		Description: "Get one job: what it does, the arguments it takes and its schedule. The script is included if you may edit the job's project.",
		Annotations: readOnly("Get job"),
	}, t.getJob)
	mcp.AddTool(server, &mcp.Tool{
		Name: "run_job",
		Description: "Start a run of a job and wait briefly for it to finish. Give a value for every argument that has no default. " +
			"If the status is still running when this returns, call get_run with the run's id to follow it. " +
			"A job where requires_file_upload is true also needs the file, base64 encoded in file_base64.",
		Annotations: &mcp.ToolAnnotations{Title: "Run job"},
	}, t.runJob)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_run",
		Description: "Get a run: its status, exit code and output. For a run in progress the output is what it has printed so far. Set wait_seconds to wait for it to finish.",
		Annotations: readOnly("Get run"),
	}, t.getRun)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_runs",
		Description: "List a job's recent runs, newest first, without their output.",
		Annotations: readOnly("List runs"),
	}, t.listRuns)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "cancel_run",
		Description: "Stop a run that is in progress.",
		Annotations: &mcp.ToolAnnotations{Title: "Cancel run", IdempotentHint: true},
	}, t.cancelRun)
	mcp.AddTool(server, &mcp.Tool{
		Name: "create_job",
		Description: "Create a job in a project. Needs the edit permission on the project. The script is run as an executable file, " +
			"so it must start with a shebang line such as #!/bin/bash. An argument named NAME reaches the script as the environment variable JANUS_ARG_NAME.",
		Annotations: &mcp.ToolAnnotations{Title: "Create job", DestructiveHint: &notDestructive},
	}, t.createJob)
	mcp.AddTool(server, &mcp.Tool{
		Name: "update_job",
		Description: "Change a job. Needs the edit permission on the job's project. Only the fields you give are changed, everything else stays as it is. " +
			"Call get_job first to see the job as it is now. Every change is kept as a version that can be restored from the web UI.",
		Annotations: &mcp.ToolAnnotations{Title: "Update job", IdempotentHint: true},
	}, t.updateJob)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "delete_job",
		Description: "Delete a job for good, along with its run history, versions, schedule and webhooks. Needs the edit permission on the job's project. This cannot be undone.",
		Annotations: &mcp.ToolAnnotations{Title: "Delete job", IdempotentHint: true},
	}, t.deleteJob)
}

// audit records something the caller changed
func (t *mcpTools) audit(entry auditEntry) {
	recordAuditAs(t.db, auditActor{Email: t.caller.Email, ID: t.caller.UserID, Source: "mcp", IP: t.caller.IP, App: t.caller.App}, entry)
}

var errMCPJobNotFound = errors.New("job not found")
var errMCPRunNotFound = errors.New("run not found")
var errMCPProjectNotFound = errors.New("project not found")

// loadJob loads a job, with its project, for a caller who is a member of that project
func (t *mcpTools) loadJob(ctx context.Context, jobID int) (*ent.Job, error) {
	j, err := t.db.Job.Query().Where(job.IDEQ(jobID)).WithProject().Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, errMCPJobNotFound
		}
		return nil, errors.New("failed to get job")
	}
	if j.Edges.Project == nil || !canUserViewProject(t.db, t.caller.UserID, j.Edges.Project.ID) {
		return nil, errMCPJobNotFound
	}
	return j, nil
}

// loadRun loads a run, with its job and project, for a caller who is a member of that project
func (t *mcpTools) loadRun(ctx context.Context, runID int) (*ent.JobHistory, error) {
	h, err := t.db.JobHistory.Query().Where(jobhistory.IDEQ(runID)).WithJob().WithProject().Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, errMCPRunNotFound
		}
		return nil, errors.New("failed to get run")
	}
	if h.Edges.Project == nil || h.Edges.Job == nil || !canUserViewProject(t.db, t.caller.UserID, h.Edges.Project.ID) {
		return nil, errMCPRunNotFound
	}
	return h, nil
}

type mcpProject struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	NumberOfJobs int    `json:"number_of_jobs"`
	CanEdit      bool   `json:"can_edit" jsonschema:"whether you may create and delete jobs in this project"`
}

type mcpListProjectsOutput struct {
	Projects []mcpProject `json:"projects"`
}

func (t *mcpTools) listProjects(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, mcpListProjectsOutput, error) {
	out := mcpListProjectsOutput{Projects: []mcpProject{}}
	memberships, err := t.db.ProjectUser.Query().
		Where(projectuser.HasUserWith(user.IDEQ(t.caller.UserID))).
		WithProject(func(q *ent.ProjectQuery) { q.WithJobs() }).
		All(ctx)
	if err != nil {
		return nil, out, errors.New("failed to get projects")
	}
	for _, m := range memberships {
		p := m.Edges.Project
		if p == nil {
			continue
		}
		out.Projects = append(out.Projects, mcpProject{ID: p.ID, Name: p.Name, Description: p.Description, NumberOfJobs: len(p.Edges.Jobs), CanEdit: m.CanEdit})
	}
	sort.Slice(out.Projects, func(a, b int) bool { return out.Projects[a].Name < out.Projects[b].Name })
	return nil, out, nil
}

// mcpJob is a job as the tools describe it
type mcpJob struct {
	APIJob
	Script *string `json:"script,omitempty" jsonschema:"the job's script, only present if you may edit the job's project"`
}

type mcpListJobsInput struct {
	ProjectID int `json:"project_id" jsonschema:"id of the project, from list_projects"`
}

type mcpListJobsOutput struct {
	Jobs []mcpJob `json:"jobs"`
}

func (t *mcpTools) listJobs(ctx context.Context, _ *mcp.CallToolRequest, in mcpListJobsInput) (*mcp.CallToolResult, mcpListJobsOutput, error) {
	out := mcpListJobsOutput{Jobs: []mcpJob{}}
	if !canUserViewProject(t.db, t.caller.UserID, in.ProjectID) {
		return nil, out, errMCPProjectNotFound
	}
	jobs, err := t.db.Job.Query().Where(job.HasProjectWith(project.IDEQ(in.ProjectID))).Order(ent.Asc(job.FieldName)).All(ctx)
	if err != nil {
		return nil, out, errors.New("failed to get jobs")
	}
	for _, j := range jobs {
		out.Jobs = append(out.Jobs, mcpJob{APIJob: apiJobFromEnt(j, in.ProjectID)})
	}
	return nil, out, nil
}

type mcpJobInput struct {
	JobID int `json:"job_id" jsonschema:"id of the job, from list_jobs"`
}

func (t *mcpTools) getJob(ctx context.Context, _ *mcp.CallToolRequest, in mcpJobInput) (*mcp.CallToolResult, mcpJob, error) {
	j, err := t.loadJob(ctx, in.JobID)
	if err != nil {
		return nil, mcpJob{}, err
	}
	out := mcpJob{APIJob: apiJobFromEnt(j, j.Edges.Project.ID)}
	// The same people who can open the job's edit page, where the script is shown
	if canUserEditProject(t.db, t.caller.UserID, j.Edges.Project.ID) {
		out.Script = &j.Script
	}
	return nil, out, nil
}

// mcpRun is a run as the tools describe it
type mcpRun struct {
	APIRun
	OutputTruncated bool `json:"output_truncated,omitempty" jsonschema:"true when the output was long and only its end is included"`
}

// tailOutput keeps the end of a long output, cut at a line break where there is one
func tailOutput(output string, max int) (string, bool) {
	if len(output) <= max {
		return output, false
	}
	tail := strings.ToValidUTF8(output[len(output)-max:], "")
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < len(tail)-1 {
		tail = tail[i+1:]
	}
	return tail, true
}

// runWithOutput reads a run again and describes it with its output
func (t *mcpTools) runWithOutput(ctx context.Context, runID int) (mcpRun, error) {
	h, err := t.db.JobHistory.Query().Where(jobhistory.IDEQ(runID)).WithJob().WithProject().Only(ctx)
	if err != nil || h.Edges.Job == nil || h.Edges.Project == nil {
		return mcpRun{}, errors.New("failed to get run")
	}
	run := mcpRun{APIRun: apiRunWithOutput(t.config, h)}
	output, truncated := tailOutput(*run.Output, mcpMaxOutputBytes)
	run.Output = &output
	run.OutputTruncated = truncated
	return run, nil
}

// waitSeconds reads a tool's wait_seconds, which may be left out
func waitSeconds(requested *int, fallback int) (time.Duration, error) {
	seconds := fallback
	if requested != nil {
		seconds = *requested
	}
	if seconds < 0 || seconds > mcpMaxWaitSeconds {
		return 0, fmt.Errorf("wait_seconds must be from 0 to %d", mcpMaxWaitSeconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

// waitForRun returns when the run is no longer in progress, when wait has passed, or when
// the request is abandoned
func (t *mcpTools) waitForRun(ctx context.Context, runID int, wait time.Duration) {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		h, err := t.db.JobHistory.Get(ctx, runID)
		if err != nil || h.Status != "running" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

type mcpRunJobInput struct {
	JobID       int               `json:"job_id" jsonschema:"id of the job to run"`
	Arguments   map[string]string `json:"arguments,omitempty" jsonschema:"values for the job's arguments, by argument name. An argument left out takes its default."`
	WaitSeconds *int              `json:"wait_seconds,omitempty" jsonschema:"how long to wait for the run to finish before returning, 0 to 45, 15 if left out"`
	FileBase64  *string           `json:"file_base64,omitempty" jsonschema:"the file for a job where requires_file_upload is true: its bytes in standard base64. The script finds it as ./file. Leave out for any other job."`
}

// decodeRunFile reads the file an agent sent with a run. Line breaks and spaces are
// ignored, and the URL-safe alphabet and missing padding are accepted, since encoders differ.
func decodeRunFile(encoded string) ([]byte, error) {
	cleaned := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		case '-':
			return '+'
		case '_':
			return '/'
		}
		return r
	}, encoded)
	file, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(cleaned, "="))
	if err != nil {
		return nil, errors.New("file_base64 is not valid base64. Send the file's bytes base64 encoded, with nothing before or after")
	}
	// Never nil: a file that was sent and is empty is still written for the script
	return append([]byte{}, file...), nil
}

func (t *mcpTools) runJob(ctx context.Context, _ *mcp.CallToolRequest, in mcpRunJobInput) (*mcp.CallToolResult, mcpRun, error) {
	wait, err := waitSeconds(in.WaitSeconds, mcpDefaultRunWaitSeconds)
	if err != nil {
		return nil, mcpRun{}, err
	}
	j, err := t.loadJob(ctx, in.JobID)
	if err != nil {
		return nil, mcpRun{}, err
	}
	// The same rule as the REST API: a job that needs a file gets one with every run, and
	// a file for a job that takes none is a mistake worth pointing out. An empty value for
	// a job that takes none is only an agent filling in every field.
	var file []byte
	switch {
	case j.RequiresFileUpload && in.FileBase64 == nil:
		return nil, mcpRun{}, fmt.Errorf("this job needs a file with every run: send its bytes base64 encoded in file_base64, up to about %d MB", mcpMaxFileBytes(t.config)>>20)
	case j.RequiresFileUpload:
		if file, err = decodeRunFile(*in.FileBase64); err != nil {
			return nil, mcpRun{}, err
		}
	case in.FileBase64 != nil && *in.FileBase64 != "":
		return nil, mcpRun{}, errors.New("this job does not take a file, leave file_base64 out")
	}
	args, err := resolveRunArguments(j.Arguments, in.Arguments)
	if err != nil {
		return nil, mcpRun{}, err
	}
	history, err := startRun(t.db, t.config, j, runRequest{
		Trigger:    triggerMCP,
		ActorEmail: t.caller.Email,
		ActorID:    t.caller.UserID,
		Arguments:  args,
		File:       file,
	})
	if err != nil {
		return nil, mcpRun{}, errors.New("failed to start run")
	}
	details := fmt.Sprintf("Started run #%d", history.ID)
	if file != nil {
		details += fmt.Sprintf(" with a file of %d bytes", len(file))
	}
	t.audit(auditEntry{Action: "job.run", TargetType: "job", TargetID: j.ID, TargetName: j.Name, Project: j.Edges.Project, Details: details})
	t.waitForRun(ctx, history.ID, wait)
	run, err := t.runWithOutput(ctx, history.ID)
	if err != nil {
		return nil, mcpRun{}, fmt.Errorf("run #%d was started but could not be read back", history.ID)
	}
	if len(run.Parameters) == 0 {
		// The run's own record gets its parameters a moment after it starts
		run.Parameters = apiParametersFromArgs(args)
	}
	return nil, run, nil
}

type mcpGetRunInput struct {
	RunID       int  `json:"run_id" jsonschema:"id of the run"`
	WaitSeconds *int `json:"wait_seconds,omitempty" jsonschema:"how long to wait for a run in progress to finish before returning, 0 to 45, 0 if left out"`
}

func (t *mcpTools) getRun(ctx context.Context, _ *mcp.CallToolRequest, in mcpGetRunInput) (*mcp.CallToolResult, mcpRun, error) {
	wait, err := waitSeconds(in.WaitSeconds, 0)
	if err != nil {
		return nil, mcpRun{}, err
	}
	h, err := t.loadRun(ctx, in.RunID)
	if err != nil {
		return nil, mcpRun{}, err
	}
	if h.Status == "running" && wait > 0 {
		t.waitForRun(ctx, h.ID, wait)
	}
	run, err := t.runWithOutput(ctx, h.ID)
	return nil, run, err
}

type mcpListRunsInput struct {
	JobID int `json:"job_id" jsonschema:"id of the job"`
	Limit int `json:"limit,omitempty" jsonschema:"how many runs to return, 1 to 100, 20 if left out"`
}

type mcpListRunsOutput struct {
	Runs []mcpRun `json:"runs"`
}

func (t *mcpTools) listRuns(ctx context.Context, _ *mcp.CallToolRequest, in mcpListRunsInput) (*mcp.CallToolResult, mcpListRunsOutput, error) {
	out := mcpListRunsOutput{Runs: []mcpRun{}}
	if in.Limit == 0 {
		in.Limit = 20
	}
	if in.Limit < 1 || in.Limit > 100 {
		return nil, out, errors.New("limit must be from 1 to 100")
	}
	j, err := t.loadJob(ctx, in.JobID)
	if err != nil {
		return nil, out, err
	}
	runs, err := t.db.JobHistory.Query().
		Where(jobhistory.HasJobWith(job.IDEQ(j.ID))).
		Order(ent.Desc(jobhistory.FieldCreatedAt), ent.Desc(jobhistory.FieldID)).
		Limit(in.Limit).
		All(ctx)
	if err != nil {
		return nil, out, errors.New("failed to get runs")
	}
	for _, h := range runs {
		out.Runs = append(out.Runs, mcpRun{APIRun: apiRunFromEnt(t.config, h, j.ID, j.Edges.Project.ID)})
	}
	return nil, out, nil
}

type mcpCancelRunInput struct {
	RunID int `json:"run_id" jsonschema:"id of the run to stop"`
}

func (t *mcpTools) cancelRun(ctx context.Context, _ *mcp.CallToolRequest, in mcpCancelRunInput) (*mcp.CallToolResult, mcpRun, error) {
	h, err := t.loadRun(ctx, in.RunID)
	if err != nil {
		return nil, mcpRun{}, err
	}
	if !cancelRun(h.ID, t.caller.Email) {
		return nil, mcpRun{}, fmt.Errorf("run is not in progress, its status is %s", h.Status)
	}
	t.audit(auditEntry{Action: "run.cancel", TargetType: "job", TargetID: h.Edges.Job.ID, TargetName: h.Edges.Job.Name, Project: h.Edges.Project, Details: fmt.Sprintf("Cancelled run #%d", h.ID)})
	waitForRunToEnd(t.db, h.ID, cancelWait)
	run, err := t.runWithOutput(ctx, h.ID)
	if err != nil {
		return nil, mcpRun{}, errors.New("run was cancelled but could not be read back")
	}
	return nil, run, nil
}

type mcpJobArgumentInput struct {
	Name          string   `json:"name" jsonschema:"letters, digits and underscores, not starting with a digit. The script reads it as JANUS_ARG_ followed by the name in upper case."`
	Type          string   `json:"type,omitempty" jsonschema:"string (the default), number, date or datetime"`
	DefaultValue  string   `json:"default_value,omitempty" jsonschema:"value used when a run does not give one. An argument without a default has to be given on every run."`
	AllowedValues []string `json:"allowed_values,omitempty" jsonschema:"if set, the only values a run may use. Needs a default_value that is one of them."`
	Sensitive     bool     `json:"sensitive,omitempty" jsonschema:"hide the value in run history"`
}

type mcpCreateJobInput struct {
	ProjectID           int                   `json:"project_id" jsonschema:"id of the project to create the job in, it must be one where can_edit is true"`
	Name                string                `json:"name" jsonschema:"name of the job, unique within the project"`
	Script              string                `json:"script" jsonschema:"the script to run, starting with a shebang line such as #!/bin/bash"`
	Description         string                `json:"description,omitempty" jsonschema:"what the job does, shown to the people who run it"`
	Arguments           []mcpJobArgumentInput `json:"arguments,omitempty" jsonschema:"inputs a run can be given"`
	TimeoutSeconds      int                   `json:"timeout_seconds,omitempty" jsonschema:"a run is stopped after this long, the server's default if left out"`
	CronSchedule        string                `json:"cron_schedule,omitempty" jsonschema:"five field cron expression to run the job on, for example 0 6 * * 1-5"`
	ScheduleEnabled     bool                  `json:"schedule_enabled,omitempty" jsonschema:"turn the schedule on. Needs cron_schedule, and a default for every argument."`
	ScheduleTimezone    string                `json:"schedule_timezone,omitempty" jsonschema:"IANA time zone the schedule is read in, such as America/Chicago. The server's time zone if left out."`
	AllowConcurrentRuns bool                  `json:"allow_concurrent_runs,omitempty" jsonschema:"let a run start while another run of the job is in progress"`
	RequiresFileUpload  bool                  `json:"requires_file_upload,omitempty" jsonschema:"every run of the job must be given a file, which the script finds as ./file in its working directory. A scheduled run of such a job gets no file."`
}

var argumentNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var jobArgumentTypes = map[string]bool{"string": true, "number": true, "date": true, "datetime": true}

// jobArgumentsFromMCP checks the arguments of a job an agent wants to create. It is
// stricter than the web form about names and types: the form's own controls keep a person
// from getting those wrong, nothing does that for a tool call.
func jobArgumentsFromMCP(inputs []mcpJobArgumentInput) ([]schema.JobArgument, error) {
	arguments := make([]schema.JobArgument, 0, len(inputs))
	seen := map[string]bool{}
	for _, in := range inputs {
		name := strings.TrimSpace(in.Name)
		if !argumentNamePattern.MatchString(name) {
			return nil, fmt.Errorf("argument name %q is not valid, use letters, digits and underscores and do not start with a digit", in.Name)
		}
		if seen[strings.ToUpper(name)] {
			return nil, fmt.Errorf("argument %s is listed more than once", name)
		}
		seen[strings.ToUpper(name)] = true
		if in.Type != "" && !jobArgumentTypes[in.Type] {
			return nil, fmt.Errorf("argument %s has type %q, it must be string, number, date or datetime", name, in.Type)
		}
		arg, err := normalizeJobArgument(schema.JobArgument{
			Name:          name,
			Type:          in.Type,
			DefaultValue:  in.DefaultValue,
			AllowedValues: in.AllowedValues,
			Sensitive:     in.Sensitive,
		})
		if err != nil {
			return nil, err
		}
		arguments = append(arguments, arg)
	}
	return arguments, nil
}

func (t *mcpTools) createJob(ctx context.Context, _ *mcp.CallToolRequest, in mcpCreateJobInput) (*mcp.CallToolResult, mcpJob, error) {
	if !canUserViewProject(t.db, t.caller.UserID, in.ProjectID) {
		return nil, mcpJob{}, errMCPProjectNotFound
	}
	if !canUserEditProject(t.db, t.caller.UserID, in.ProjectID) {
		return nil, mcpJob{}, errors.New("you do not have permission to create jobs in this project")
	}
	p, err := t.db.Project.Get(ctx, in.ProjectID)
	if err != nil {
		return nil, mcpJob{}, errMCPProjectNotFound
	}
	name := strings.TrimSpace(in.Name)
	if err := checkJobNameAndScript(name, in.Script); err != nil {
		return nil, mcpJob{}, err
	}
	if in.TimeoutSeconds < 0 {
		return nil, mcpJob{}, errors.New("timeout_seconds cannot be negative")
	}
	timeout := in.TimeoutSeconds
	if timeout == 0 {
		if jobConfig, err := getJobConfig(ctx, t.db); err == nil && jobConfig.DefaultTimeoutSeconds > 0 {
			timeout = jobConfig.DefaultTimeoutSeconds
		}
	}
	arguments, err := jobArgumentsFromMCP(in.Arguments)
	if err != nil {
		return nil, mcpJob{}, err
	}
	j, err := createJob(ctx, t.db, p, jobSpec{
		Name:                name,
		Description:         in.Description,
		Script:              in.Script,
		TimeoutSeconds:      timeout,
		CronSchedule:        strings.TrimSpace(in.CronSchedule),
		ScheduleEnabled:     in.ScheduleEnabled,
		ScheduleTimezone:    strings.TrimSpace(in.ScheduleTimezone),
		AllowConcurrentRuns: in.AllowConcurrentRuns,
		RequiresFileUpload:  in.RequiresFileUpload,
		Arguments:           arguments,
		CreatedByAPI:        true,
	}, t.caller.Email)
	if j != nil {
		t.audit(auditEntry{Action: "job.create", TargetType: "job", TargetID: j.ID, TargetName: j.Name, Project: p})
	}
	var inputErr *jobInputError
	if errors.As(err, &inputErr) {
		return nil, mcpJob{}, inputErr
	}
	// A job whose first version could not be recorded still exists, and is returned
	if err != nil && j == nil {
		return nil, mcpJob{}, errors.New("failed to create job")
	}
	out := mcpJob{APIJob: apiJobFromEnt(j, p.ID), Script: &j.Script}
	return nil, out, nil
}

// checkJobNameAndScript applies the rules a tool call's job name and script have to meet
func checkJobNameAndScript(name string, script string) error {
	if name == "" {
		return errors.New("name is required")
	}
	if len(name) > 255 {
		return errors.New("name is too long, it must be at most 255 characters")
	}
	if strings.TrimSpace(script) == "" {
		return errors.New("script is required")
	}
	if !strings.HasPrefix(script, "#!") {
		return errors.New("script must start with a shebang line such as #!/bin/bash, it is run as an executable file")
	}
	return nil
}

// mcpUpdateJobInput changes part of a job. Every field but the id is optional, and a
// pointer, so that leaving a field out can be told apart from setting it to nothing.
type mcpUpdateJobInput struct {
	JobID       int     `json:"job_id" jsonschema:"id of the job to change"`
	Name        *string `json:"name,omitempty" jsonschema:"new name, unique within the project"`
	Script      *string `json:"script,omitempty" jsonschema:"new script, the whole of it, starting with a shebang line such as #!/bin/bash"`
	Description *string `json:"description,omitempty" jsonschema:"new description"`
	// A pointer to the list: an empty list removes every argument, leaving it out keeps them
	Arguments           *[]mcpJobArgumentInput `json:"arguments,omitempty" jsonschema:"the job's arguments, replacing all of the existing ones. Include the ones to keep, an empty list removes them all. A sensitive argument the job already has keeps its hidden default when default_value is left out."`
	TimeoutSeconds      *int                   `json:"timeout_seconds,omitempty" jsonschema:"a run is stopped after this long"`
	CronSchedule        *string                `json:"cron_schedule,omitempty" jsonschema:"five field cron expression to run the job on"`
	ScheduleEnabled     *bool                  `json:"schedule_enabled,omitempty" jsonschema:"turn the schedule on or off. On needs a cron_schedule, and a default for every argument."`
	ScheduleTimezone    *string                `json:"schedule_timezone,omitempty" jsonschema:"IANA time zone the schedule is read in, empty for the server's time zone"`
	AllowConcurrentRuns *bool                  `json:"allow_concurrent_runs,omitempty" jsonschema:"let a run start while another run of the job is in progress"`
	RequiresFileUpload  *bool                  `json:"requires_file_upload,omitempty" jsonschema:"whether every run of the job must be given a file, which the script finds as ./file in its working directory"`
}

type mcpUpdateJobOutput struct {
	mcpJob
	Changes string `json:"changes" jsonschema:"which parts of the job were changed"`
}

// keepHiddenDefaults fills in the default of a sensitive argument that was sent without
// one, from the argument of the same name the job already has. get_job never shows such a
// default, so an agent sending the arguments back cannot include it, and without this it
// would be wiped by any change to the list.
func keepHiddenDefaults(inputs []mcpJobArgumentInput, existing []schema.JobArgument) []mcpJobArgumentInput {
	kept := make([]mcpJobArgumentInput, len(inputs))
	copy(kept, inputs)
	for i, in := range kept {
		if !in.Sensitive || in.DefaultValue != "" {
			continue
		}
		for _, have := range existing {
			if have.Sensitive && have.Name == strings.TrimSpace(in.Name) {
				kept[i].DefaultValue = have.DefaultValue
			}
		}
	}
	return kept
}

func (t *mcpTools) updateJob(ctx context.Context, _ *mcp.CallToolRequest, in mcpUpdateJobInput) (*mcp.CallToolResult, mcpUpdateJobOutput, error) {
	none := mcpUpdateJobOutput{}
	j, err := t.loadJob(ctx, in.JobID)
	if err != nil {
		return nil, none, err
	}
	if !canUserEditProject(t.db, t.caller.UserID, j.Edges.Project.ID) {
		return nil, none, errors.New("you do not have permission to change jobs in this project")
	}
	if in.Name == nil && in.Script == nil && in.Description == nil && in.Arguments == nil && in.TimeoutSeconds == nil &&
		in.CronSchedule == nil && in.ScheduleEnabled == nil && in.ScheduleTimezone == nil && in.AllowConcurrentRuns == nil && in.RequiresFileUpload == nil {
		return nil, none, errors.New("nothing to change, give at least one field besides job_id")
	}
	// Start from the job as it is, so what is not mentioned (notifications among it, which
	// an agent cannot set) is left alone
	spec := jobSpecFromJob(j)
	if in.Name != nil {
		spec.Name = strings.TrimSpace(*in.Name)
	}
	if in.Script != nil {
		spec.Script = *in.Script
	}
	if in.Name != nil || in.Script != nil {
		if err := checkJobNameAndScript(spec.Name, spec.Script); err != nil {
			return nil, none, err
		}
	}
	if in.Description != nil {
		spec.Description = *in.Description
	}
	if in.TimeoutSeconds != nil {
		if *in.TimeoutSeconds <= 0 {
			return nil, none, errors.New("timeout_seconds must be more than 0")
		}
		spec.TimeoutSeconds = *in.TimeoutSeconds
	}
	if in.CronSchedule != nil {
		spec.CronSchedule = strings.TrimSpace(*in.CronSchedule)
	}
	if in.ScheduleEnabled != nil {
		spec.ScheduleEnabled = *in.ScheduleEnabled
	}
	if in.ScheduleTimezone != nil {
		spec.ScheduleTimezone = strings.TrimSpace(*in.ScheduleTimezone)
	}
	if in.AllowConcurrentRuns != nil {
		spec.AllowConcurrentRuns = *in.AllowConcurrentRuns
	}
	if in.RequiresFileUpload != nil {
		spec.RequiresFileUpload = *in.RequiresFileUpload
	}
	if in.Arguments != nil {
		arguments, err := jobArgumentsFromMCP(keepHiddenDefaults(*in.Arguments, j.Arguments))
		if err != nil {
			return nil, none, err
		}
		spec.Arguments = arguments
	}
	updated, err := updateJob(ctx, t.db, j, spec, t.caller.Email)
	changes := ""
	if updated != nil {
		changes = describeJobEdit(j, updated)
		t.audit(auditEntry{Action: "job.edit", TargetType: "job", TargetID: updated.ID, TargetName: updated.Name, Project: j.Edges.Project, Details: changes})
	}
	var inputErr *jobInputError
	if errors.As(err, &inputErr) {
		return nil, none, inputErr
	}
	// A job whose new version could not be recorded was still changed, and is returned
	if err != nil && updated == nil {
		return nil, none, errors.New("failed to update job")
	}
	out := mcpUpdateJobOutput{mcpJob: mcpJob{APIJob: apiJobFromEnt(updated, j.Edges.Project.ID), Script: &updated.Script}, Changes: changes}
	return nil, out, nil
}

type mcpDeleteJobOutput struct {
	Deleted   bool   `json:"deleted"`
	JobID     int    `json:"job_id"`
	Name      string `json:"name"`
	ProjectID int    `json:"project_id"`
}

func (t *mcpTools) deleteJob(ctx context.Context, _ *mcp.CallToolRequest, in mcpJobInput) (*mcp.CallToolResult, mcpDeleteJobOutput, error) {
	j, err := t.loadJob(ctx, in.JobID)
	if err != nil {
		return nil, mcpDeleteJobOutput{}, err
	}
	if !canUserEditProject(t.db, t.caller.UserID, j.Edges.Project.ID) {
		return nil, mcpDeleteJobOutput{}, errors.New("you do not have permission to delete jobs in this project")
	}
	// Also removes the job's schedule and inbound webhooks
	if err := deleteJob(ctx, t.db, j); err != nil {
		return nil, mcpDeleteJobOutput{}, errors.New("failed to delete job")
	}
	t.audit(auditEntry{Action: "job.delete", TargetType: "job", TargetID: j.ID, TargetName: j.Name, Project: j.Edges.Project})
	return nil, mcpDeleteJobOutput{Deleted: true, JobID: j.ID, Name: j.Name, ProjectID: j.Edges.Project.ID}, nil
}
