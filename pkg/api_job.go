package pkg

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/jobhistory"
	"github.com/lbrictson/janus/ent/project"
)

// The job API follows the same rule as the web UI: a caller reaches a project's jobs and
// runs only if they are a member of the project, and a member may start and cancel runs.
// A job's script is never returned.

type APIJobArgument struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	AllowedValues []string `json:"allowed_values"`
	// DefaultValue is left empty for a sensitive argument, see HasDefault
	DefaultValue string `json:"default_value"`
	HasDefault   bool   `json:"has_default"`
	Sensitive    bool   `json:"sensitive"`
}

type APIJob struct {
	ID                  int              `json:"id"`
	ProjectID           int              `json:"project_id"`
	Name                string           `json:"name"`
	Description         string           `json:"description"`
	Arguments           []APIJobArgument `json:"arguments"`
	RequiresFileUpload  bool             `json:"requires_file_upload"`
	TimeoutSeconds      int              `json:"timeout_seconds"`
	AllowConcurrentRuns bool             `json:"allow_concurrent_runs"`
	CronSchedule        string           `json:"cron_schedule"`
	ScheduleEnabled     bool             `json:"schedule_enabled"`
	ScheduleTimezone    string           `json:"schedule_timezone"`
}

type APIRunParameter struct {
	Name string `json:"name"`
	// Value is masked for a sensitive argument
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive"`
}

type APIRun struct {
	ID        int `json:"id"`
	JobID     int `json:"job_id"`
	ProjectID int `json:"project_id"`
	// Status is running, success, failed or cancelled
	Status      string            `json:"status"`
	Trigger     string            `json:"trigger"`
	TriggeredBy string            `json:"triggered_by"`
	StartedAt   time.Time         `json:"started_at"`
	DurationMs  int64             `json:"duration_ms"`
	ExitCode    int               `json:"exit_code"`
	Parameters  []APIRunParameter `json:"parameters"`
	// Output is only filled in when a single run is fetched. For a run that is still
	// going it is what the run has printed so far.
	Output *string `json:"output,omitempty"`
	URL    string  `json:"url"`
}

const maskedValue = "****"

func apiJobFromEnt(j *ent.Job, projectID int) APIJob {
	args := make([]APIJobArgument, 0, len(j.Arguments))
	for _, a := range j.Arguments {
		arg := APIJobArgument{
			Name:          a.Name,
			Type:          a.Type,
			AllowedValues: a.AllowedValues,
			DefaultValue:  a.DefaultValue,
			HasDefault:    a.DefaultValue != "",
			Sensitive:     a.Sensitive,
		}
		if arg.AllowedValues == nil {
			arg.AllowedValues = []string{}
		}
		if a.Sensitive {
			arg.DefaultValue = ""
		}
		args = append(args, arg)
	}
	return APIJob{
		ID:                  j.ID,
		ProjectID:           projectID,
		Name:                j.Name,
		Description:         j.Description,
		Arguments:           args,
		RequiresFileUpload:  j.RequiresFileUpload,
		TimeoutSeconds:      j.TimeoutSeconds,
		AllowConcurrentRuns: j.AllowConcurrentRuns,
		CronSchedule:        j.CronSchedule,
		ScheduleEnabled:     j.ScheduleEnabled,
		ScheduleTimezone:    j.ScheduleTimezone,
	}
}

func apiRunFromEnt(config Config, h *ent.JobHistory, jobID int, projectID int) APIRun {
	params := make([]APIRunParameter, 0, len(h.Parameters))
	for _, p := range h.Parameters {
		value := p.Value
		if p.Sensitive {
			value = maskedValue
		}
		params = append(params, APIRunParameter{Name: p.Name, Value: value, Sensitive: p.Sensitive})
	}
	return APIRun{
		ID:          h.ID,
		JobID:       jobID,
		ProjectID:   projectID,
		Status:      h.Status,
		Trigger:     h.Trigger,
		TriggeredBy: h.TriggeredByEmail,
		StartedAt:   h.CreatedAt,
		DurationMs:  h.DurationMs,
		ExitCode:    h.ExitCode,
		Parameters:  params,
		URL:         fmt.Sprintf("%s/projects/%d/jobs/%d/run/%d", config.ServerURL, projectID, jobID, h.ID),
	}
}

// apiCaller is the user the request's API key belongs to
func apiCaller(c echo.Context) (int, string) {
	id, _ := c.Get("userID").(int)
	email, _ := c.Get("email").(string)
	return id, email
}

// apiLoadJob loads the job named in the URL for a caller who is a member of its project.
// When it returns nil it has already written the error response.
func apiLoadJob(c echo.Context, db *ent.Client) *ent.Job {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, APIError{ErrorMessage: "invalid job id"})
		return nil
	}
	j, err := db.Job.Query().Where(job.IDEQ(id)).WithProject().Only(c.Request().Context())
	if err != nil {
		if ent.IsNotFound(err) {
			c.JSON(http.StatusNotFound, APIError{ErrorMessage: "job not found"})
			return nil
		}
		c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "failed to get job"})
		return nil
	}
	callerID, _ := apiCaller(c)
	// Same answer as a job that does not exist, so job ids cannot be probed
	if j.Edges.Project == nil || !canUserViewProject(db, callerID, j.Edges.Project.ID) {
		c.JSON(http.StatusNotFound, APIError{ErrorMessage: "job not found"})
		return nil
	}
	return j
}

// apiLoadRun loads the run named in the URL for a caller who is a member of its project.
// When it returns nil it has already written the error response.
func apiLoadRun(c echo.Context, db *ent.Client) *ent.JobHistory {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, APIError{ErrorMessage: "invalid run id"})
		return nil
	}
	h, err := db.JobHistory.Query().Where(jobhistory.IDEQ(id)).WithJob().WithProject().Only(c.Request().Context())
	if err != nil {
		if ent.IsNotFound(err) {
			c.JSON(http.StatusNotFound, APIError{ErrorMessage: "run not found"})
			return nil
		}
		c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "failed to get run"})
		return nil
	}
	callerID, _ := apiCaller(c)
	if h.Edges.Project == nil || h.Edges.Job == nil || !canUserViewProject(db, callerID, h.Edges.Project.ID) {
		c.JSON(http.StatusNotFound, APIError{ErrorMessage: "run not found"})
		return nil
	}
	return h
}

// apiGetProjectJobs lists the jobs of a project the caller is a member of
func apiGetProjectJobs(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		projectID, err := strconv.Atoi(c.Param("id"))
		if err != nil {
			return c.JSON(http.StatusBadRequest, APIError{ErrorMessage: "invalid project id"})
		}
		callerID, _ := apiCaller(c)
		if !canUserViewProject(db, callerID, projectID) {
			return c.JSON(http.StatusNotFound, APIError{ErrorMessage: "project not found"})
		}
		jobs, err := db.Job.Query().Where(job.HasProjectWith(project.IDEQ(projectID))).Order(ent.Asc(job.FieldName)).All(c.Request().Context())
		if err != nil {
			return c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "failed to get jobs"})
		}
		resp := make([]APIJob, 0, len(jobs))
		for _, j := range jobs {
			resp = append(resp, apiJobFromEnt(j, projectID))
		}
		return c.JSON(http.StatusOK, resp)
	}
}

func apiGetJob(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		j := apiLoadJob(c, db)
		if j == nil {
			return nil
		}
		return c.JSON(http.StatusOK, apiJobFromEnt(j, j.Edges.Project.ID))
	}
}

// apiRunJob starts a run. The body is optional JSON: {"arguments": {"NAME": "value"}}.
// A job that needs a file is run with a multipart/form-data body instead, see
// readMultipartRunRequest. It answers as soon as the run has started, poll the run to see
// how it ends.
func apiRunJob(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		type Body struct {
			Arguments map[string]string `json:"arguments"`
		}
		j := apiLoadJob(c, db)
		if j == nil {
			return nil
		}
		body := new(Body)
		var file []byte
		hasFile := false
		if isMultipartRequest(c) {
			arguments, f, ok, err := readMultipartRunRequest(c)
			if err != nil {
				return c.JSON(http.StatusBadRequest, APIError{ErrorMessage: err.Error()})
			}
			body.Arguments, file, hasFile = arguments, f, ok
		} else if c.Request().ContentLength != 0 {
			if err := c.Bind(body); err != nil {
				return c.JSON(http.StatusBadRequest, APIError{ErrorMessage: `invalid request body, expected JSON like {"arguments": {"NAME": "value"}}`})
			}
		}
		if j.RequiresFileUpload && !hasFile {
			return c.JSON(http.StatusBadRequest, APIError{ErrorMessage: `this job needs a file: send the request as multipart/form-data with the file in a part named "file"`})
		}
		if !j.RequiresFileUpload && hasFile {
			return c.JSON(http.StatusBadRequest, APIError{ErrorMessage: "this job does not take a file"})
		}
		args, err := resolveRunArguments(j.Arguments, body.Arguments)
		if err != nil {
			return c.JSON(http.StatusBadRequest, APIError{ErrorMessage: err.Error()})
		}
		callerID, callerEmail := apiCaller(c)
		history, err := startRun(db, config, j, runRequest{
			Trigger:    triggerAPI,
			ActorEmail: callerEmail,
			ActorID:    callerID,
			Arguments:  args,
			File:       file,
		})
		if err != nil {
			return c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "failed to start run"})
		}
		recordAudit(c, db, auditEntry{Action: "job.run", TargetType: "job", TargetID: j.ID, TargetName: j.Name, Project: j.Edges.Project, Details: fmt.Sprintf("Started run #%d", history.ID)})
		run := apiRunFromEnt(config, history, j.ID, j.Edges.Project.ID)
		// The run's own record gets its parameters a moment later, the caller already knows them
		run.Parameters = apiParametersFromArgs(args)
		return c.JSON(http.StatusAccepted, run)
	}
}

func isMultipartRequest(c echo.Context) bool {
	return strings.HasPrefix(c.Request().Header.Get(echo.HeaderContentType), echo.MIMEMultipartForm)
}

// readMultipartRunRequest reads a multipart/form-data run request. It may have two parts:
// "arguments", the same JSON object of argument values a JSON body carries, and "file", the
// file for a job that needs one. Any other part is refused, so a misspelled name is noticed.
// hasFile says whether a file was sent, it may be empty.
func readMultipartRunRequest(c echo.Context) (arguments map[string]string, file []byte, hasFile bool, err error) {
	form, err := c.MultipartForm()
	if err != nil {
		return nil, nil, false, fmt.Errorf("invalid multipart/form-data body")
	}
	for name, values := range form.Value {
		if name != "arguments" {
			return nil, nil, false, fmt.Errorf(`unexpected form field %q, expected "arguments" and "file"`, name)
		}
		if len(values) != 1 {
			return nil, nil, false, fmt.Errorf(`send "arguments" once`)
		}
		if err := json.Unmarshal([]byte(values[0]), &arguments); err != nil {
			return nil, nil, false, fmt.Errorf(`invalid "arguments" field, expected JSON like {"NAME": "value"}`)
		}
	}
	for name, files := range form.File {
		if name != "file" {
			return nil, nil, false, fmt.Errorf(`unexpected file %q, send the file in a part named "file"`, name)
		}
		if len(files) != 1 {
			return nil, nil, false, fmt.Errorf("send one file, a job takes a single file")
		}
		src, err := files[0].Open()
		if err != nil {
			return nil, nil, false, fmt.Errorf("could not read the file")
		}
		defer src.Close()
		file, err = io.ReadAll(src)
		if err != nil {
			return nil, nil, false, fmt.Errorf("could not read the file")
		}
		hasFile = true
	}
	return arguments, file, hasFile, nil
}

func apiParametersFromArgs(args []JobRuntimeArg) []APIRunParameter {
	params := make([]APIRunParameter, 0, len(args))
	for _, a := range args {
		value := a.Value
		if a.Sensitive {
			value = maskedValue
		}
		params = append(params, APIRunParameter{Name: a.Name, Value: value, Sensitive: a.Sensitive})
	}
	return params
}

// apiGetJobRuns lists a job's runs, newest first. ?limit= sets how many, 20 by default and 100 at most.
func apiGetJobRuns(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		j := apiLoadJob(c, db)
		if j == nil {
			return nil
		}
		limit := 20
		if raw := c.QueryParam("limit"); raw != "" {
			l, err := strconv.Atoi(raw)
			if err != nil || l < 1 || l > 100 {
				return c.JSON(http.StatusBadRequest, APIError{ErrorMessage: "limit must be a number from 1 to 100"})
			}
			limit = l
		}
		runs, err := db.JobHistory.Query().
			Where(jobhistory.HasJobWith(job.IDEQ(j.ID))).
			Order(ent.Desc(jobhistory.FieldCreatedAt), ent.Desc(jobhistory.FieldID)).
			Limit(limit).
			All(c.Request().Context())
		if err != nil {
			return c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "failed to get runs"})
		}
		resp := make([]APIRun, 0, len(runs))
		for _, h := range runs {
			resp = append(resp, apiRunFromEnt(config, h, j.ID, j.Edges.Project.ID))
		}
		return c.JSON(http.StatusOK, resp)
	}
}

// apiRunWithOutput is a run with its output: what it has printed so far while it is
// running, the stored output once it has finished.
func apiRunWithOutput(config Config, h *ent.JobHistory) APIRun {
	run := apiRunFromEnt(config, h, h.Edges.Job.ID, h.Edges.Project.ID)
	output := h.Output
	if h.Status == "running" {
		if live, ok := getJobOutput(h.ID); ok {
			output = live
		}
	}
	run.Output = &output
	return run
}

func apiGetRun(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		h := apiLoadRun(c, db)
		if h == nil {
			return nil
		}
		return c.JSON(http.StatusOK, apiRunWithOutput(config, h))
	}
}

// apiCancelRun stops a run that is in progress and answers with the run as it then stands
func apiCancelRun(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		h := apiLoadRun(c, db)
		if h == nil {
			return nil
		}
		_, callerEmail := apiCaller(c)
		if !cancelRun(h.ID, callerEmail) {
			return c.JSON(http.StatusConflict, APIError{ErrorMessage: fmt.Sprintf("run is not in progress, its status is %s", h.Status)})
		}
		recordAudit(c, db, auditEntry{Action: "run.cancel", TargetType: "job", TargetID: h.Edges.Job.ID, TargetName: h.Edges.Job.Name, Project: h.Edges.Project, Details: fmt.Sprintf("Cancelled run #%d", h.ID)})
		waitForRunToEnd(db, h.ID, cancelWait)
		updated, err := db.JobHistory.Query().Where(jobhistory.IDEQ(h.ID)).WithJob().WithProject().Only(c.Request().Context())
		if err != nil {
			return c.JSON(http.StatusInternalServerError, APIError{ErrorMessage: "run was cancelled but could not be read back"})
		}
		return c.JSON(http.StatusOK, apiRunWithOutput(config, updated))
	}
}
