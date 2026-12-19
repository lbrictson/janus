package pkg

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/labstack/echo/v4"
	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/jobhistory"
	"github.com/lbrictson/janus/ent/schema"
)

func renderCreateJobView(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		jobConfig, _ := getJobConfig(c.Request().Context(), db)
		projectID := c.Param("project_id")
		projectIDInt, err := strconv.Atoi(projectID)
		if err != nil {
			return renderErrorPage(c, "Error converting project ID to integer", http.StatusBadRequest)
		}
		self, _ := getSelf(c, db)
		if canUserEditProject(db, self.ID, projectIDInt) == false {
			return renderErrorPage(c, "You do not have permission to edit this project", http.StatusForbidden)
		}
		p, err := db.Project.Get(c.Request().Context(), projectIDInt)
		if err != nil {
			return renderErrorPage(c, "Error getting project from database", http.StatusInternalServerError)
		}
		n, err := db.NotificationChannel.Query().All(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting notification channels", http.StatusInternalServerError)
		}
		return c.Render(http.StatusOK, "create-job", map[string]any{
			"Project":              p,
			"NotificationChannels": n,
			"DefaultTimeout":       jobConfig.DefaultTimeoutSeconds,
			"ServerTimezone":       serverTimezone(),
		})
	}
}

func formCreateJob(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		// Define our form structure to use Echo's binding
		type JobArgForm struct {
			Name          string `form:"arg_names[]"`
			DefaultValue  string `form:"arg_defaults[]"`
			AllowedValues string `form:"arg_allowed_values[]"`
			Sensitive     string `form:"arg_sensitive[]"`
		}

		type Form struct {
			Name                      string `form:"name"`
			Description               string `form:"description"`
			TimeoutSeconds            int    `form:"timeout_seconds"`
			CronSchedule              string `form:"cron_schedule"`
			ScheduleEnabled           string `form:"schedule_enabled"`
			AllowConcurrentRuns       string `form:"allow_concurrent_runs"`
			RequiresFileUpload        string `form:"requires_file_upload"`
			NotifyOnStartChannelIDs   []int  `form:"notify_on_start_channel_ids"`
			NotifyOnSuccessChannelIDs []int  `form:"notify_on_success_channel_ids"`
			NotifyOnFailureChannelIDs []int  `form:"notify_on_failure_channel_ids"`
			Arguments                 []JobArgForm
			Script                    string `form:"script"`
		}

		projectID := c.Param("project_id")
		scheduleEnabled := c.FormValue("schedule_enabled") == "on"
		allowConcurrentRuns := c.FormValue("allow_concurrent_runs") == "on"
		requiresFileUpload := c.FormValue("requires_file_upload") == "on"
		// Parse the form
		var form Form
		if err := c.Bind(&form); err != nil {
			slog.Error("error binding form data", "error", err)
			return renderErrorPage(c, "Invalid form data", http.StatusBadRequest)
		}
		// Default timeout if not set
		if form.TimeoutSeconds == 0 {
			form.TimeoutSeconds = 3600 // Default 1 hour
		}

		// Get project
		projectIDInt, err := strconv.Atoi(projectID)
		if err != nil {
			return renderErrorPage(c, "Error converting project ID to integer", http.StatusBadRequest)
		}
		if !canUserEditProject(db, self.ID, projectIDInt) {
			return renderErrorPage(c, "You do not have permission to create jobs", http.StatusForbidden)
		}
		project, err := db.Project.Get(c.Request().Context(), projectIDInt)
		if err != nil {
			slog.Error("error getting project", "error", err)
			return renderErrorPage(c, "Error getting project", http.StatusInternalServerError)
		}

		// Process arguments from form data
		needToScheduleCron := false
		arguments, doesJobHaveArgumentWithoutDefaultValue, err := parseJobArgumentsForm(c.Request().Form)
		if err != nil {
			return renderErrorPage(c, err.Error(), http.StatusBadRequest)
		}
		// The time zone is checked even while the schedule is off, so a bad one is never saved
		scheduleTimezone := strings.TrimSpace(c.FormValue("schedule_timezone"))
		if err := validateScheduleTimezone(scheduleTimezone); err != nil {
			return renderErrorPage(c, "Error in schedule time zone: "+err.Error(), http.StatusBadRequest)
		}
		cronNextRunTime := time.Now()
		if scheduleEnabled {
			if doesJobHaveArgumentWithoutDefaultValue {
				return renderErrorPage(c, "All arguments must have a default value when scheduling is enabled", http.StatusBadRequest)
			}
			if form.CronSchedule != "" {
				n, cronParseError := parseJobSchedule(form.CronSchedule, scheduleTimezone)
				if cronParseError != nil {
					slog.Error("error parsing cron schedule", "error", cronParseError)
					return renderErrorPage(c, "Error parsing cron schedule "+cronParseError.Error(), http.StatusBadRequest)
				}
				cronNextRunTime = n.Next(time.Now())
			} else {
				return renderErrorPage(c, "Cron schedule is required when schedule is enabled", http.StatusBadRequest)
			}
			needToScheduleCron = true
		}
		var startChannels []int
		var successChannels []int
		var failureChannels []int

		// Note the [] after the field name - this is important for multiple values
		startChannelIDs := c.Request().Form["notify_on_start_channel_ids[]"]
		successChannelIDs := c.Request().Form["notify_on_success_channel_ids[]"]
		failureChannelIDs := c.Request().Form["notify_on_failure_channel_ids[]"]

		// Process start channels
		for _, id := range startChannelIDs {
			if channelID, err := strconv.Atoi(id); err == nil {
				startChannels = append(startChannels, channelID)
			}
		}

		// Process success channels
		for _, id := range successChannelIDs {
			if channelID, err := strconv.Atoi(id); err == nil {
				successChannels = append(successChannels, channelID)
			}
		}

		// Process failure channels
		for _, id := range failureChannelIDs {
			if channelID, err := strconv.Atoi(id); err == nil {
				failureChannels = append(failureChannels, channelID)
			}
		}
		// Create the job
		job, err := db.Job.Create().
			SetName(form.Name).
			SetDescription(form.Description).
			SetTimeoutSeconds(form.TimeoutSeconds).
			SetCronSchedule(form.CronSchedule).
			SetScheduleEnabled(scheduleEnabled).
			SetScheduleTimezone(scheduleTimezone).
			SetAllowConcurrentRuns(allowConcurrentRuns).
			SetArguments(arguments).
			SetRequiresFileUpload(requiresFileUpload).
			SetNotifyOnStartChannelIds(startChannels).
			SetNotifyOnSuccessChannelIds(successChannels).
			SetNotifyOnFailureChannelIds(failureChannels).
			SetProject(project).
			SetScript(form.Script).
			SetLastEditTime(time.Now()).
			SetLastRunTime(time.Now()).
			SetLastRunSuccess(true).
			SetNextCronRunTime(cronNextRunTime).
			Save(c.Request().Context())

		if err != nil {
			slog.Error("failed to create job",
				"error", err,
				"project_id", projectID,
				"job_name", form.Name,
			)
			return renderErrorPage(c, "Error creating job", http.StatusInternalServerError)
		}

		slog.Info("job created successfully",
			"job_id", job.ID,
			"project_id", projectID,
			"job_name", form.Name,
		)
		if needToScheduleCron {
			addCronJob(db, job)
		}
		recordAudit(c, db, auditEntry{Action: "job.create", TargetType: "job", TargetID: job.ID, TargetName: job.Name, Project: project})
		// Create the version
		_, err = db.JobVersion.Create().
			SetJob(job).
			SetName(job.Name).
			SetDescription(job.Description).
			SetCronSchedule(job.CronSchedule).
			SetScheduleEnabled(job.ScheduleEnabled).
			SetScheduleTimezone(job.ScheduleTimezone).
			SetScript(job.Script).
			SetAllowConcurrentRuns(job.AllowConcurrentRuns).
			SetArguments(arguments).
			SetRequiresFileUpload(job.RequiresFileUpload).
			SetChangedByEmail(self.Email).
			SetCreatedAt(time.Now()).
			Save(c.Request().Context())
		if err != nil {
			slog.Error("error creating job version", "error", err)
			return renderErrorPage(c, "Error creating job version", http.StatusInternalServerError)
		}
		// Redirect to the project view page
		return c.Redirect(http.StatusSeeOther, fmt.Sprintf("/projects/%s", projectID))
	}
}

// parseJobArgumentsForm reads a job's arguments from the create/edit job form. Every argument
// row posts one value per field, so the fields are matched up by position. It also reports
// whether any argument has no default value, which rules out scheduling the job.
func parseJobArgumentsForm(form url.Values) ([]schema.JobArgument, bool, error) {
	argNames := form["arg_names[]"]
	argTypes := form["arg_types[]"]
	argDefaults := form["arg_defaults[]"]
	argAllowedValues := form["arg_allowed_values[]"]
	argSensitive := form["arg_sensitive[]"]
	valueAt := func(values []string, i int) string {
		if i < len(values) {
			return values[i]
		}
		return ""
	}
	hasArgumentWithoutDefault := false
	arguments := make([]schema.JobArgument, 0)
	for i := 0; i < len(argNames); i++ {
		if argNames[i] == "" {
			continue
		}
		defaultValue := valueAt(argDefaults, i)
		var allowedValues []string
		if raw := valueAt(argAllowedValues, i); raw != "" {
			allowedValues = strings.Split(raw, ",")
			for j := range allowedValues {
				allowedValues[j] = strings.TrimSpace(allowedValues[j])
			}
		}
		if len(allowedValues) > 0 {
			if defaultValue == "" {
				return nil, false, fmt.Errorf("Default value is required for argument %s", argNames[i])
			}
			defaultValueValid := false
			for _, v := range allowedValues {
				if v == defaultValue {
					defaultValueValid = true
					break
				}
			}
			if !defaultValueValid {
				return nil, false, fmt.Errorf("Default value must be one of the allowed values for argument %s", argNames[i])
			}
		}
		if defaultValue == "" {
			hasArgumentWithoutDefault = true
		}
		argType := valueAt(argTypes, i)
		if argType == "" {
			argType = "string" // Default type
		}
		argument := schema.JobArgument{
			Name:          argNames[i],
			Type:          argType,
			DefaultValue:  defaultValue,
			AllowedValues: allowedValues,
			Sensitive:     valueAt(argSensitive, i) == "true",
		}
		// A default is used as is by schedules and webhooks, so it has to be a value a run would accept
		if defaultValue != "" {
			if err := validateArgumentValue(argument, defaultValue); err != nil {
				return nil, false, fmt.Errorf("Default value is not valid. %s", err.Error())
			}
		}
		arguments = append(arguments, argument)
	}
	return arguments, hasArgumentWithoutDefault, nil
}

func renderEditJobPage(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		type FrontendNotificationChannel struct {
			ent.NotificationChannel
			Selected bool
		}
		self, _ := getSelf(c, db)
		jobID := c.Param("job_id")
		jobIDInt, err := strconv.Atoi(jobID)
		if err != nil {
			return renderErrorPage(c, "Error converting job ID to integer", http.StatusBadRequest)
		}
		j, err := db.Job.Query().Where(job.IDEQ(jobIDInt)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}
		if !canUserEditProject(db, self.ID, j.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to edit this job", http.StatusForbidden)
		}
		allNotificationChannels, err := db.NotificationChannel.Query().All(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting notification channels", http.StatusInternalServerError)
		}
		failureChannels := make([]FrontendNotificationChannel, 0)
		successChannels := make([]FrontendNotificationChannel, 0)
		startChannels := make([]FrontendNotificationChannel, 0)
		for _, nc := range allNotificationChannels {
			failureChannels = append(failureChannels, FrontendNotificationChannel{
				NotificationChannel: *nc,
				Selected:            false,
			})
			successChannels = append(successChannels, FrontendNotificationChannel{
				NotificationChannel: *nc,
				Selected:            false,
			})
			startChannels = append(startChannels, FrontendNotificationChannel{
				NotificationChannel: *nc,
				Selected:            false,
			})
		}
		for _, nc := range j.NotifyOnFailureChannelIds {
			for i := range failureChannels {
				if failureChannels[i].ID == nc {
					failureChannels[i].Selected = true
				}
			}
		}
		for _, nc := range j.NotifyOnSuccessChannelIds {
			for i := range successChannels {
				if successChannels[i].ID == nc {
					successChannels[i].Selected = true
				}
			}
		}
		for _, nc := range j.NotifyOnStartChannelIds {
			for i := range startChannels {
				if startChannels[i].ID == nc {
					startChannels[i].Selected = true
				}
			}
		}
		lines := strings.Split(j.Script, "\n")
		totalLinesInScript := len(lines)
		if totalLinesInScript < 6 {
			totalLinesInScript = 6
		}
		existingArgs, err := json.Marshal(j.Arguments)
		if err != nil {
			return renderErrorPage(c, "Error marshalling job arguments", http.StatusInternalServerError)
		}
		return c.Render(http.StatusOK, "edit-job", map[string]any{
			"Job":             j,
			"Project":         j.Edges.Project,
			"FailureChannels": failureChannels,
			"SuccessChannels": successChannels,
			"StartChannels":   startChannels,
			"ExistingArgs":    template.HTML(existingArgs),
			"ScriptLines":     totalLinesInScript,
			"ServerTimezone":  serverTimezone(),
		})
	}
}

func formEditJob(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		// Define our form structure to use Echo's binding
		type JobArgForm struct {
			Name          string `form:"arg_names[]"`
			DefaultValue  string `form:"arg_defaults[]"`
			AllowedValues string `form:"arg_allowed_values[]"`
			Sensitive     string `form:"arg_sensitive[]"`
		}

		type Form struct {
			Name                      string `form:"name"`
			Description               string `form:"description"`
			TimeoutSeconds            int    `form:"timeout_seconds"`
			CronSchedule              string `form:"cron_schedule"`
			ScheduleEnabled           string `form:"schedule_enabled"`
			AllowConcurrentRuns       string `form:"allow_concurrent_runs"`
			RequiresFileUpload        string `form:"requires_file_upload"`
			NotifyOnStartChannelIDs   []int  `form:"notify_on_start_channel_ids"`
			NotifyOnSuccessChannelIDs []int  `form:"notify_on_success_channel_ids"`
			NotifyOnFailureChannelIDs []int  `form:"notify_on_failure_channel_ids"`
			Arguments                 []JobArgForm
			Script                    string `form:"script"`
		}

		jobID := c.Param("job_id")
		jobIDInt, err := strconv.Atoi(jobID)
		if err != nil {
			return renderErrorPage(c, "Error converting job ID to integer", http.StatusBadRequest)
		}
		j, err := db.Job.Query().Where(job.IDEQ(jobIDInt)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}
		if !canUserEditProject(db, self.ID, j.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to edit this job", http.StatusForbidden)
		}
		// Parse the form
		var form Form
		if err := c.Bind(&form); err != nil {
			slog.Error("error binding form data", "error", err)
			return renderErrorPage(c, "Invalid form data", http.StatusBadRequest)
		}
		// Default timeout if not set
		if form.TimeoutSeconds == 0 {
			form.TimeoutSeconds = 3600 // Default 1 hour
		}
		scheduleEnabled := c.FormValue("schedule_enabled") == "on"
		allowConcurrentRuns := c.FormValue("allow_concurrent_runs") == "on"
		requiresFileUpload := c.FormValue("requires_file_upload") == "on"
		needToScheduleCron := false
		arguments, doesJobHaveArgumentWithoutDefaultValue, err := parseJobArgumentsForm(c.Request().Form)
		if err != nil {
			return renderErrorPage(c, err.Error(), http.StatusBadRequest)
		}
		// The time zone is checked even while the schedule is off, so a bad one is never saved
		scheduleTimezone := strings.TrimSpace(c.FormValue("schedule_timezone"))
		if err := validateScheduleTimezone(scheduleTimezone); err != nil {
			return renderErrorPage(c, "Error in schedule time zone: "+err.Error(), http.StatusBadRequest)
		}
		cronNextRunTime := time.Now()
		if scheduleEnabled {
			if doesJobHaveArgumentWithoutDefaultValue {
				return renderErrorPage(c, "All arguments must have a default value when scheduling is enabled", http.StatusBadRequest)
			}
			if form.CronSchedule != "" {
				n, cronParseError := parseJobSchedule(form.CronSchedule, scheduleTimezone)
				if cronParseError != nil {
					slog.Error("error parsing cron schedule", "error", cronParseError)
					return renderErrorPage(c, "Error parsing cron schedule "+cronParseError.Error(), http.StatusBadRequest)
				}
				cronNextRunTime = n.Next(time.Now())
			} else {
				return renderErrorPage(c, "Cron schedule is required when schedule is enabled", http.StatusBadRequest)
			}
			needToScheduleCron = true
		}
		var startChannels []int
		var successChannels []int
		var failureChannels []int

		// Note the [] after the field name - this is important for multiple values
		startChannelIDs := c.Request().Form["notify_on_start_channel_ids[]"]
		successChannelIDs := c.Request().Form["notify_on_success_channel_ids[]"]
		failureChannelIDs := c.Request().Form["notify_on_failure_channel_ids[]"]

		// Process start channels
		for _, id := range startChannelIDs {
			if channelID, err := strconv.Atoi(id); err == nil {
				startChannels = append(startChannels, channelID)
			}
		}

		// Process success channels
		for _, id := range successChannelIDs {
			if channelID, err := strconv.Atoi(id); err == nil {
				successChannels = append(successChannels, channelID)
			}
		}

		// Process failure channels
		for _, id := range failureChannelIDs {
			if channelID, err := strconv.Atoi(id); err == nil {
				failureChannels = append(failureChannels, channelID)
			}
		}
		updatedJob, err := db.Job.UpdateOneID(jobIDInt).
			SetName(form.Name).
			SetDescription(form.Description).
			SetTimeoutSeconds(form.TimeoutSeconds).
			SetCronSchedule(form.CronSchedule).
			SetScheduleEnabled(scheduleEnabled).
			SetScheduleTimezone(scheduleTimezone).
			SetAllowConcurrentRuns(allowConcurrentRuns).
			SetArguments(arguments).
			SetRequiresFileUpload(requiresFileUpload).
			SetNotifyOnStartChannelIds(startChannels).
			SetNotifyOnSuccessChannelIds(successChannels).
			SetNotifyOnFailureChannelIds(failureChannels).
			SetScript(form.Script).
			SetLastEditTime(time.Now()).
			SetNextCronRunTime(cronNextRunTime).
			Save(c.Request().Context())
		if err != nil {
			slog.Error("error updating job", "error", err)
			return renderErrorPage(c, "Error updating job", http.StatusInternalServerError)
		}
		// Schedule with the saved job so a changed schedule takes effect, and stop a schedule that was turned off
		if needToScheduleCron {
			addCronJob(db, updatedJob)
		} else {
			removeCronJob(updatedJob)
		}
		recordAudit(c, db, auditEntry{Action: "job.edit", TargetType: "job", TargetID: updatedJob.ID, TargetName: updatedJob.Name, Project: j.Edges.Project, Details: describeJobEdit(j, updatedJob)})
		// Create the version
		_, err = db.JobVersion.Create().
			SetJob(j).
			SetName(form.Name).
			SetDescription(form.Description).
			SetCronSchedule(form.CronSchedule).
			SetScheduleEnabled(scheduleEnabled).
			SetScheduleTimezone(scheduleTimezone).
			SetAllowConcurrentRuns(allowConcurrentRuns).
			SetArguments(arguments).
			SetRequiresFileUpload(requiresFileUpload).
			SetScript(form.Script).
			SetChangedByEmail(self.Email).
			SetCreatedAt(time.Now()).
			Save(c.Request().Context())
		if err != nil {
			slog.Error("error creating job version", "error", err)
			return renderErrorPage(c, "Error creating job version", http.StatusInternalServerError)
		}
		return c.Redirect(http.StatusSeeOther, fmt.Sprintf("/projects/%d", j.Edges.Project.ID))
	}
}

func hookDeleteJob(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		jobID := c.Param("job_id")
		jobIDInt, err := strconv.Atoi(jobID)
		if err != nil {
			return renderErrorPage(c, "Error converting job ID to integer", http.StatusBadRequest)
		}
		j, err := db.Job.Query().Where(job.IDEQ(jobIDInt)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}
		if !canUserEditProject(db, self.ID, j.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to delete this job", http.StatusForbidden)
		}
		// Also removes the job's schedule and inbound webhooks
		err = deleteJob(c.Request().Context(), db, j)
		if err != nil {
			slog.Error("error deleting job", "error", err)
			return renderErrorPage(c, "Error deleting job", http.StatusInternalServerError)
		}
		recordAudit(c, db, auditEntry{Action: "job.delete", TargetType: "job", TargetID: j.ID, TargetName: j.Name, Project: j.Edges.Project})
		return c.Redirect(http.StatusSeeOther, fmt.Sprintf("/projects/%d", j.Edges.Project.ID))
	}
}

func renderRunJobView(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		jobID := c.Param("job_id")
		jobIDInt, err := strconv.Atoi(jobID)
		if err != nil {
			return renderErrorPage(c, "Error converting job ID to integer", http.StatusBadRequest)
		}
		j, err := db.Job.Query().Where(job.IDEQ(jobIDInt)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}
		// Any member of the project can run its jobs, only editors can change them
		if !canUserRunProject(db, self.ID, j.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to run this job", http.StatusForbidden)
		}
		// Show the most recent run (if any) next to the form so its output is on the same page
		latest, _ := db.JobHistory.Query().
			Where(jobhistory.HasJobWith(job.IDEQ(j.ID))).
			Order(ent.Desc(jobhistory.FieldCreatedAt)).
			First(c.Request().Context())
		return renderJobWorkbench(c, db, j, latest, true, canUserEditProject(db, self.ID, j.Edges.Project.ID))
	}
}

// renderJobWorkbench renders a job's page: the run form, the output of one run
// (streamed live while it is running) and the job's recent runs, all on one screen.
// history may be nil when the job has never run. canRun shows the run form and the cancel
// button, canEdit the links to the job's settings and versions.
func renderJobWorkbench(c echo.Context, db *ent.Client, j *ent.Job, history *ent.JobHistory, canRun bool, canEdit bool) error {
	data := map[string]any{
		"Job":            j,
		"Project":        j.Edges.Project,
		"CanRun":         canRun,
		"CanEdit":        canEdit,
		"ServerTimezone": serverTimezone(),
		"History":        history,
		"Output":         "",
		"RealTimeOutput": false,
	}
	if history != nil {
		if history.Status == "running" {
			// Output is only held in memory while the job is running
			if output, ok := getJobOutput(history.ID); ok {
				data["Output"] = output
				data["RealTimeOutput"] = true
			} else {
				data["Output"] = history.Output
			}
		} else {
			data["Output"] = history.Output
		}
	}
	recent, err := db.JobHistory.Query().
		Where(jobhistory.HasJobWith(job.IDEQ(j.ID))).
		Order(ent.Desc(jobhistory.FieldCreatedAt)).
		Limit(8).
		All(c.Request().Context())
	if err != nil {
		slog.Error("error getting recent job runs", "error", err)
	}
	data["RecentRuns"] = recent
	return c.Render(http.StatusOK, "job-workbench", data)
}

func formRunJob(db *ent.Client, config Config) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		jobID := c.Param("job_id")
		jobIDInt, err := strconv.Atoi(jobID)
		if err != nil {
			return renderErrorPage(c, "Error converting job ID to integer", http.StatusBadRequest)
		}
		j, err := db.Job.Query().Where(job.IDEQ(jobIDInt)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}
		// Any member of the project can run its jobs, only editors can change them
		if !canUserRunProject(db, self.ID, j.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to run this job", http.StatusForbidden)
		}
		// The browser checks these values too, but only the server's check can be relied on
		provided := make(map[string]string)
		for _, arg := range j.Arguments {
			provided[arg.Name] = c.FormValue("arg_" + arg.Name)
		}
		argValues, err := resolveRunArguments(j.Arguments, provided)
		if err != nil {
			return renderErrorPage(c, err.Error(), http.StatusBadRequest)
		}
		fileBytes := []byte{}
		if j.RequiresFileUpload {
			file, err := c.FormFile("file")
			if err != nil {
				return renderErrorPage(c, "Error getting file from form", http.StatusBadRequest)
			}
			src, err := file.Open()
			if err != nil {
				return renderErrorPage(c, "Error opening file", http.StatusBadRequest)
			}
			defer src.Close()
			// Read all into []byte
			b, err := io.ReadAll(src)
			if err != nil {
				return renderErrorPage(c, "Error reading file", http.StatusBadRequest)
			}
			fileBytes = b
		}
		history, err := startRun(db, config, j, runRequest{
			Trigger:    triggerWebUI,
			ActorEmail: self.Email,
			ActorID:    self.ID,
			Arguments:  argValues,
			File:       fileBytes,
		})
		if err != nil {
			slog.Error("error creating job history", "error", err)
			return renderErrorPage(c, "Error creating job history", http.StatusInternalServerError)
		}
		recordAudit(c, db, auditEntry{Action: "job.run", TargetType: "job", TargetID: j.ID, TargetName: j.Name, Project: j.Edges.Project, Details: fmt.Sprintf("Started run #%d", history.ID)})
		return c.Redirect(http.StatusSeeOther, fmt.Sprintf("/projects/%d/jobs/%d/run/%d", j.Edges.Project.ID, j.ID, history.ID))
	}
}

// formCancelRun stops a run that is in progress. Anyone who may run the job may cancel it.
func formCancelRun(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		historyID, err := strconv.Atoi(c.Param("history_id"))
		if err != nil {
			return renderErrorPage(c, "Error converting history ID to integer", http.StatusBadRequest)
		}
		h, err := db.JobHistory.Query().Where(jobhistory.IDEQ(historyID)).WithJob().WithProject().Only(c.Request().Context())
		if err != nil {
			if ent.IsNotFound(err) {
				return renderErrorPage(c, "This run does not exist", http.StatusNotFound)
			}
			return renderErrorPage(c, "Error getting job history from database", http.StatusInternalServerError)
		}
		if h.Edges.Project == nil || h.Edges.Job == nil {
			return renderErrorPage(c, "This run's job no longer exists", http.StatusNotFound)
		}
		if !canUserRunProject(db, self.ID, h.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to cancel this run", http.StatusForbidden)
		}
		// A run that already finished is left as it is, the page it goes back to shows how it ended
		if cancelRun(h.ID, self.Email) {
			slog.Info("run cancelled", "history_id", h.ID, "job_id", h.Edges.Job.ID, "user", self.Email)
			recordAudit(c, db, auditEntry{Action: "run.cancel", TargetType: "job", TargetID: h.Edges.Job.ID, TargetName: h.Edges.Job.Name, Project: h.Edges.Project, Details: fmt.Sprintf("Cancelled run #%d", h.ID)})
			waitForRunToEnd(db, h.ID, cancelWait)
		}
		return c.Redirect(http.StatusSeeOther, fmt.Sprintf("/projects/%d/jobs/%d/run/%d", h.Edges.Project.ID, h.Edges.Job.ID, h.ID))
	}
}

// describeJobEdit says in a few words which parts of a job an edit changed
func describeJobEdit(before *ent.Job, after *ent.Job) string {
	changed := []string{}
	if before.Name != after.Name {
		changed = append(changed, "name")
	}
	if before.Description != after.Description {
		changed = append(changed, "description")
	}
	if before.Script != after.Script {
		changed = append(changed, "script")
	}
	beforeArgs, _ := json.Marshal(before.Arguments)
	afterArgs, _ := json.Marshal(after.Arguments)
	if string(beforeArgs) != string(afterArgs) {
		changed = append(changed, "arguments")
	}
	if before.CronSchedule != after.CronSchedule || before.ScheduleEnabled != after.ScheduleEnabled || before.ScheduleTimezone != after.ScheduleTimezone {
		changed = append(changed, "schedule")
	}
	if before.TimeoutSeconds != after.TimeoutSeconds {
		changed = append(changed, "timeout")
	}
	if before.AllowConcurrentRuns != after.AllowConcurrentRuns || before.RequiresFileUpload != after.RequiresFileUpload {
		changed = append(changed, "run settings")
	}
	if fmt.Sprint(before.NotifyOnStartChannelIds, before.NotifyOnSuccessChannelIds, before.NotifyOnFailureChannelIds) !=
		fmt.Sprint(after.NotifyOnStartChannelIds, after.NotifyOnSuccessChannelIds, after.NotifyOnFailureChannelIds) {
		changed = append(changed, "notifications")
	}
	if len(changed) == 0 {
		return "Saved with no changes"
	}
	return "Changed " + strings.Join(changed, ", ")
}

func renderJobHistorySingleItemView(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		historyID := c.Param("history_id")
		historyIDInt, err := strconv.Atoi(historyID)
		if err != nil {
			return renderErrorPage(c, "Error converting history ID to integer", http.StatusBadRequest)

		}
		h, err := db.JobHistory.Query().Where(jobhistory.IDEQ(historyIDInt)).WithJob().WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job history from database", http.StatusInternalServerError)
		}
		if !canUserViewProject(db, self.ID, h.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to view this job history", http.StatusForbidden)
		}
		if h.Edges.Job == nil {
			return renderErrorPage(c, "This run's job no longer exists", http.StatusNotFound)
		}
		j, err := db.Job.Query().Where(job.IDEQ(h.Edges.Job.ID)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}
		return renderJobWorkbench(c, db, j, h, canUserRunProject(db, self.ID, h.Edges.Project.ID), canUserEditProject(db, self.ID, h.Edges.Project.ID))
	}
}

func htmxJobHistoryOutput(db *ent.Client) echo.HandlerFunc {
	return func(c echo.Context) error {
		self, err := getSelf(c, db)
		if err != nil {
			return renderErrorPage(c, "Error getting current user", http.StatusInternalServerError)
		}
		historyID := c.Param("history_id")
		historyIDInt, err := strconv.Atoi(historyID)
		if err != nil {
			return renderErrorPage(c, "Error converting history ID to integer", http.StatusBadRequest)
		}
		h, err := db.JobHistory.Query().Where(jobhistory.IDEQ(historyIDInt)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job history from database", http.StatusInternalServerError)
		}
		if h.Edges.Project == nil || !canUserViewProject(db, self.ID, h.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to view this job history", http.StatusForbidden)
		}
		// Output is only held in memory while the job is running
		output, ok := getJobOutput(historyIDInt)
		if !ok {
			c.Response().Header().Add("HX-Refresh", "true")
			return c.String(http.StatusOK, "Reload the page to see the output")
		}
		return c.Render(http.StatusOK, "output-slot", map[string]any{
			"Output":  output,
			"History": ent.JobHistory{ID: historyIDInt},
		})
	}
}

func renderJobHistoryView(db *ent.Client) echo.HandlerFunc {
	type NiceHistory struct {
		*ent.JobHistory
		FriendlyTime     string
		FriendlyDuration string
	}
	type PaginationInfo struct {
		CurrentPage  int
		TotalPages   int
		TotalItems   int
		ItemsPerPage int
		HasPrev      bool
		HasNext      bool
		StartItem    int
		EndItem      int
		Pages        []int
	}
	return func(c echo.Context) error {
		self, _ := getSelf(c, db)
		jobID := c.Param("job_id")
		jobIDInt, err := strconv.Atoi(jobID)
		if err != nil {
			return renderErrorPage(c, "Error converting job ID to integer", http.StatusBadRequest)
		}
		j, err := db.Job.Query().Where(job.IDEQ(jobIDInt)).WithProject().Only(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job from database", http.StatusInternalServerError)
		}
		if !canUserViewProject(db, self.ID, j.Edges.Project.ID) {
			return renderErrorPage(c, "You do not have permission to view this job history", http.StatusForbidden)
		}

		// Parse pagination parameters
		page := 1
		pageStr := c.QueryParam("page")
		if pageStr != "" {
			if p, err := strconv.Atoi(pageStr); err == nil && p > 0 {
				page = p
			}
		}

		limit := 50
		limitStr := c.QueryParam("limit")
		if limitStr != "" {
			if l, err := strconv.Atoi(limitStr); err == nil && l > 0 && l <= 100 {
				limit = l
			}
		}

		// Get total count
		totalCount, err := db.JobHistory.Query().Where(jobhistory.HasJobWith(job.IDEQ(jobIDInt))).Count(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error counting job histories", http.StatusInternalServerError)
		}

		// Calculate pagination values
		totalPages := (totalCount + limit - 1) / limit
		if page > totalPages && totalPages > 0 {
			page = totalPages
		}
		offset := (page - 1) * limit

		// Get paginated histories
		histories, err := db.JobHistory.Query().
			Where(jobhistory.HasJobWith(job.IDEQ(jobIDInt))).
			WithProject().
			WithJob().
			Order(ent.Desc(jobhistory.FieldCreatedAt)).
			Limit(limit).
			Offset(offset).
			All(c.Request().Context())
		if err != nil {
			return renderErrorPage(c, "Error getting job histories from database", http.StatusInternalServerError)
		}

		niceHistories := make([]NiceHistory, 0)
		for _, h := range histories {
			niceHistories = append(niceHistories, NiceHistory{
				JobHistory:   h,
				FriendlyTime: humanize.Time(h.CreatedAt),
			})
		}

		// Calculate page numbers to display
		pages := []int{}
		startPage := page - 2
		if startPage < 1 {
			startPage = 1
		}
		endPage := startPage + 4
		if endPage > totalPages {
			endPage = totalPages
		}
		if endPage-startPage < 4 && startPage > 1 {
			startPage = endPage - 4
			if startPage < 1 {
				startPage = 1
			}
		}
		for i := startPage; i <= endPage; i++ {
			pages = append(pages, i)
		}

		// Calculate item range
		startItem := offset + 1
		endItem := offset + len(histories)
		if totalCount == 0 {
			startItem = 0
		}

		pagination := PaginationInfo{
			CurrentPage:  page,
			TotalPages:   totalPages,
			TotalItems:   totalCount,
			ItemsPerPage: limit,
			HasPrev:      page > 1,
			HasNext:      page < totalPages,
			StartItem:    startItem,
			EndItem:      endItem,
			Pages:        pages,
		}

		return c.Render(http.StatusOK, "job-histories", map[string]any{
			"Job":        j,
			"History":    niceHistories,
			"Project":    j.Edges.Project,
			"Pagination": pagination,
		})
	}
}
