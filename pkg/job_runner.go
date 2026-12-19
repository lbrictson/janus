package pkg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/jobhistory"
	"github.com/lbrictson/janus/ent/project"
	"github.com/lbrictson/janus/ent/schema"
	"github.com/lbrictson/janus/ent/secret"
	"github.com/lbrictson/janus/pkg/notification_sender"
)

// runningJobOutputs holds the output of jobs that are still running, keyed by history ID.
// Job goroutines write to it while HTTP handlers read it, so only touch it through the helpers below.
var runningJobOutputs = make(map[int][]string)
var runningJobOutputsLock = &sync.RWMutex{}

func startJobOutput(historyID int) {
	runningJobOutputsLock.Lock()
	defer runningJobOutputsLock.Unlock()
	runningJobOutputs[historyID] = []string{}
}

func appendJobOutput(historyID int, line string) {
	runningJobOutputsLock.Lock()
	defer runningJobOutputsLock.Unlock()
	runningJobOutputs[historyID] = append(runningJobOutputs[historyID], line)
}

// getJobOutput returns the output collected so far and whether the job is still tracked as running
func getJobOutput(historyID int) (string, bool) {
	runningJobOutputsLock.RLock()
	defer runningJobOutputsLock.RUnlock()
	lines, ok := runningJobOutputs[historyID]
	if !ok {
		return "", false
	}
	return strings.Join(lines, "\n"), true
}

func removeJobOutput(historyID int) {
	runningJobOutputsLock.Lock()
	defer runningJobOutputsLock.Unlock()
	delete(runningJobOutputs, historyID)
}

// runCancellers holds the function that stops each run in progress, keyed by history ID
var runCancellers = make(map[int]context.CancelCauseFunc)
var runCancellersLock = &sync.Mutex{}

// runCancelledError is why a run's context ended when a person stopped it
type runCancelledError struct {
	By string
}

func (e *runCancelledError) Error() string {
	return "cancelled by " + e.By
}

func registerRunCanceller(historyID int, cancel context.CancelCauseFunc) {
	runCancellersLock.Lock()
	defer runCancellersLock.Unlock()
	runCancellers[historyID] = cancel
}

func unregisterRunCanceller(historyID int) {
	runCancellersLock.Lock()
	defer runCancellersLock.Unlock()
	delete(runCancellers, historyID)
}

// cancelRun stops a run that is in progress on this server. It reports false when the run
// is not in progress here, which is also the answer for a run that has just finished.
// The run records its own result, so a caller that needs the outcome must wait for it.
func cancelRun(historyID int, by string) bool {
	runCancellersLock.Lock()
	cancel, ok := runCancellers[historyID]
	runCancellersLock.Unlock()
	if !ok {
		return false
	}
	cancel(&runCancelledError{By: by})
	return true
}

type JobRuntimeArg struct {
	Name      string
	Value     string
	Sensitive bool
}

// maxRunningJobOutputLine caps how much output is buffered while waiting for a newline,
// so a script that never prints one cannot grow the buffer without bound.
const maxRunningJobOutputLine = 1 << 20

// processExitGrace is how long a finished or killed script's leftover child processes
// may keep its output pipe open before the run is wrapped up anyway.
const processExitGrace = 5 * time.Second

// defaultJobPath is only used when the server itself was started without a PATH
const defaultJobPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

func jobCallbackURL(config Config, job *ent.Job, historyID int) string {
	return fmt.Sprintf("%s/projects/%d/jobs/%d/run/%d", config.ServerURL, job.Edges.Project.ID, job.ID, historyID)
}

// loadJobNotificationChannels returns the channels a job should notify. A channel that has
// been deleted or disabled is skipped: a notification problem must never stop a job from running.
func loadJobNotificationChannels(ctx context.Context, db *ent.Client, ids []int) []*ent.NotificationChannel {
	channels := []*ent.NotificationChannel{}
	for _, id := range ids {
		nc, err := db.NotificationChannel.Get(ctx, id)
		if err != nil {
			slog.Warn("skipping notification channel that could not be loaded", "channel_id", id, "error", err)
			continue
		}
		if !nc.Enabled {
			continue
		}
		channels = append(channels, nc)
	}
	return channels
}

// runOutcome is what a notification says about a run beyond which job it was
type runOutcome struct {
	Status      notification_sender.NotificationStatus
	Duration    string
	ExitCode    int
	Output      string
	CancelledBy string
}

// notificationOutputLines and notificationOutputBytes bound how much of a run's output
// is copied into a notification
const notificationOutputLines = 15
const notificationOutputBytes = 1500

// outputTail returns the end of a run's output, short enough to fit in a chat message
func outputTail(output string, maxLines int, maxBytes int) string {
	output = strings.TrimRight(output, "\n")
	if output == "" {
		return ""
	}
	lines := strings.Split(output, "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	tail := strings.Join(lines, "\n")
	if len(tail) > maxBytes {
		tail = tail[len(tail)-maxBytes:]
		// Don't start in the middle of a multi-byte character
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
	}
	return tail
}

func notifyJobChannels(db *ent.Client, channels []*ent.NotificationChannel, config Config, job *ent.Job, history *ent.JobHistory, outcome runOutcome) {
	if len(channels) == 0 {
		return
	}
	input := notification_sender.NewNotificationInput{
		JobName:     job.Name,
		JobID:       job.ID,
		ProjectName: job.Edges.Project.Name,
		RunID:       history.ID,
		JobStatus:   outcome.Status,
		JobDuration: outcome.Duration,
		CallbackURL: jobCallbackURL(config, job, history.ID),
		Trigger:     history.Trigger,
		TriggeredBy: history.TriggeredByEmail,
		ExitCode:    outcome.ExitCode,
		CancelledBy: outcome.CancelledBy,
	}
	// Only a run that did not succeed carries its output, that is when the last lines save a click
	if outcome.Status == notification_sender.FAILURE || outcome.Status == notification_sender.CANCELLED {
		input.OutputTail = outputTail(outcome.Output, notificationOutputLines, notificationOutputBytes)
	}
	for _, n := range channels {
		// sendNotification records the outcome on the channel and in the metrics
		sendNotification(db, n, input)
	}
}

// abortRun closes out a run that could not be started, so its history never stays "running"
func abortRun(db *ent.Client, job *ent.Job, history *ent.JobHistory, config Config, reason string) {
	ctx := context.Background()
	totalJobFailures.Inc()
	_, err := db.JobHistory.UpdateOne(history).
		SetStatus("failed").
		SetOutput(reason).
		SetWasSuccessful(false).
		SetDurationMs(1).
		SetExitCode(1).
		Save(ctx)
	if err != nil {
		slog.Error("failed to update job history", "error", err)
	}
	failChannels := loadJobNotificationChannels(ctx, db, job.NotifyOnFailureChannelIds)
	notifyJobChannels(db, failChannels, config, job, history, runOutcome{
		Status:   notification_sender.FAILURE,
		Duration: "0ms",
		ExitCode: 1,
		Output:   reason,
	})
}

func runJob(db *ent.Client, job *ent.Job, history *ent.JobHistory, argValues []JobRuntimeArg, fileBytes []byte, config Config) (int, error) {
	ctx := context.Background()
	// A run can be cancelled from the moment it is picked up, not only once its script is going
	runCtx, stopRun := context.WithCancelCause(ctx)
	defer stopRun(nil)
	registerRunCanceller(history.ID, stopRun)
	defer unregisterRunCanceller(history.ID)
	// Before we run any job we need to check for max concurrency
	jConfig, err := getJobConfig(ctx, db)
	if err != nil {
		abortRun(db, job, history, config, "Unable to load job settings.  Aborting.")
		return 0, err
	}
	runningJobs, err := db.JobHistory.Query().WithJob().Where(jobhistory.StatusEQ("running")).All(ctx)
	if err != nil {
		abortRun(db, job, history, config, "Unable to check for running jobs.  Aborting.")
		return 0, err
	}
	// The run being started is already counted as running
	runningJobsCount := len(runningJobs)
	if runningJobsCount > jConfig.MaxConcurrentJobs {
		abortRun(db, job, history, config, "Max concurrent jobs reached.  Aborting.")
		return 0, fmt.Errorf("max concurrent jobs reached (%v/%v).  Aborting.", runningJobsCount, jConfig.MaxConcurrentJobs)
	}

	// If the job doesn't allow concurrent runs we abort when it is already running
	if !job.AllowConcurrentRuns {
		for _, j := range runningJobs {
			if j.Edges.Job == nil || j.Edges.Job.ID != job.ID || j.ID == history.ID {
				continue
			}
			abortRun(db, job, history, config, "Job is already running and does not allow concurrent runs.  Aborting.")
			return 0, fmt.Errorf("job is already running and does not allow concurrent runs.  Aborting.")
		}
	}
	totalJobRuns.Inc()
	// We need to gather any notification channels this job needs
	startChannels := loadJobNotificationChannels(ctx, db, job.NotifyOnStartChannelIds)
	failChannels := loadJobNotificationChannels(ctx, db, job.NotifyOnFailureChannelIds)
	successChannels := loadJobNotificationChannels(ctx, db, job.NotifyOnSuccessChannelIds)
	// Get all the secrets from the project the job is in
	availableSecrets, err := db.Secret.Query().Where(secret.HasProjectWith(project.IDEQ(job.Edges.Project.ID))).All(ctx)
	if err != nil {
		abortRun(db, job, history, config, "Unable to load project secrets.  Aborting.")
		return 0, err
	}
	params := []schema.Parameter{}
	for _, arg := range argValues {
		params = append(params, schema.Parameter{
			Name:      arg.Name,
			Value:     arg.Value,
			Sensitive: arg.Sensitive,
		})
	}
	db.JobHistory.Update().Where(jobhistory.IDEQ(history.ID)).
		SetParameters(params).
		Save(ctx)
	historyID := history.ID
	startJobOutput(historyID)
	// Remove job from output once the run has been saved
	defer removeJobOutput(historyID)
	script := injectSecretsIntoScript(job.Script, availableSecrets)
	args := make(map[string]string)
	for _, arg := range argValues {
		args[arg.Name] = arg.Value
	}
	script = injectArgsIntoScript(script, args)
	script = strings.Replace(script, "\r\n", "\n", -1)
	// Replace windows line endings with unix line endings
	script = strings.Replace(script, "\r", "\n", -1)
	envVars := []string{}
	// Jobs inherit the server's PATH, fall back to a sane one if the server has none
	if os.Getenv("PATH") == "" {
		envVars = append(envVars, "PATH="+defaultJobPath)
	}
	hiddenValues := []string{}
	for _, s := range availableSecrets {
		hiddenValues = append(hiddenValues, s.Value)
		envVars = append(envVars, fmt.Sprintf("%s=%s", formatSecretNameForJob(s.Name), s.Value))
	}
	for _, s := range argValues {
		if s.Sensitive {
			hiddenValues = append(hiddenValues, s.Value)
		}
		envVars = append(envVars, fmt.Sprintf("%s=%s", formatArgNameForJob(s.Name), s.Value))
	}
	notifyJobChannels(db, startChannels, config, job, history, runOutcome{Status: notification_sender.STARTING, Duration: "0ms"})
	// Execute the script, the timeout only covers the script itself
	scriptCtx, cancelFunc := context.WithTimeout(runCtx, time.Duration(job.TimeoutSeconds)*time.Second)
	defer cancelFunc()
	start := time.Now()
	statusCode, err := executeScript(scriptCtx, script, historyID, envVars, hiddenValues, fileBytes)
	duration := time.Since(start)
	o, _ := getJobOutput(historyID)
	var cancelled *runCancelledError
	switch {
	case err == nil:
		// Set the history as successful
		db.JobHistory.Update().Where(jobhistory.IDEQ(historyID)).
			SetStatus("success").
			SetDurationMs(duration.Milliseconds()).
			SetOutput(o).
			SetExitCode(statusCode).
			SetWasSuccessful(true).
			Save(ctx)
		db.Job.UpdateOne(job).
			SetLastRunTime(time.Now()).
			SetLastRunSuccess(true).Save(ctx)
		totalJobSuccesses.Inc()
		notifyJobChannels(db, successChannels, config, job, history, runOutcome{
			Status:   notification_sender.SUCCESS,
			Duration: duration.String(),
			ExitCode: statusCode,
			Output:   o,
		})
	case errors.As(err, &cancelled):
		// A person stopped the run. It is recorded apart from a failure, but the people
		// who hear about failures hear about it too: the job did not do its work.
		err = fmt.Errorf("cancelled by %s", cancelled.By)
		o = fmt.Sprintf("%s\n\nCancelled by %s", o, cancelled.By)
		db.JobHistory.Update().Where(jobhistory.IDEQ(historyID)).
			SetStatus("cancelled").
			SetDurationMs(duration.Milliseconds()).
			SetOutput(o).
			SetExitCode(statusCode).
			SetWasSuccessful(false).
			Save(ctx)
		db.Job.UpdateOne(job).SetLastRunSuccess(false).
			SetLastRunTime(time.Now()).
			Save(ctx)
		totalJobCancellations.Inc()
		notifyJobChannels(db, failChannels, config, job, history, runOutcome{
			Status:      notification_sender.CANCELLED,
			Duration:    duration.String(),
			ExitCode:    statusCode,
			Output:      o,
			CancelledBy: cancelled.By,
		})
	default:
		// Set the history as failed
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("timeout after %d seconds", job.TimeoutSeconds)
		}
		o = fmt.Sprintf("%s\n\nError: %s", o, err.Error())
		db.JobHistory.Update().Where(jobhistory.IDEQ(historyID)).
			SetStatus("failed").
			SetDurationMs(duration.Milliseconds()).
			SetOutput(o).
			SetExitCode(statusCode).
			SetWasSuccessful(false).
			Save(ctx)
		db.Job.UpdateOne(job).SetLastRunSuccess(false).
			SetLastRunTime(time.Now()).
			Save(ctx)
		totalJobFailures.Inc()
		notifyJobChannels(db, failChannels, config, job, history, runOutcome{
			Status:   notification_sender.FAILURE,
			Duration: duration.String(),
			ExitCode: statusCode,
			Output:   o,
		})
	}
	return statusCode, err
}

func injectSecretsIntoScript(script string, secrets []*ent.Secret) string {
	for _, s := range secrets {
		script = strings.ReplaceAll(script, fmt.Sprintf("{{%s}}", formatSecretNameForJob(s.Name)), s.Value)
	}
	return script
}

func injectArgsIntoScript(script string, args map[string]string) string {
	for k, v := range args {
		script = strings.ReplaceAll(script, fmt.Sprintf("{{%s}}", formatArgNameForJob(k)), v)
	}
	return script
}

func formatSecretNameForJob(name string) string {
	return strings.ToUpper(fmt.Sprintf("JANUS_SECRET_%s", name))
}

func formatArgNameForJob(name string) string {
	return strings.ToUpper(fmt.Sprintf("JANUS_ARG_%s", name))
}

// jobOutputWriter collects a running script's stdout and stderr line by line,
// masking hidden values, so the output can be streamed to the UI while the job runs.
type jobOutputWriter struct {
	mu           sync.Mutex
	runID        int
	hiddenValues []string
	buf          []byte
}

func (w *jobOutputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.emit(w.buf[:i])
		w.buf = w.buf[i+1:]
	}
	// A very long line is passed on in pieces rather than held until its newline arrives
	for len(w.buf) > maxRunningJobOutputLine {
		w.emit(w.buf[:maxRunningJobOutputLine])
		w.buf = w.buf[maxRunningJobOutputLine:]
	}
	return len(p), nil
}

// Flush emits whatever is left after the script's final newline
func (w *jobOutputWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.emit(w.buf)
		w.buf = nil
	}
}

func (w *jobOutputWriter) emit(line []byte) {
	appendJobOutput(w.runID, maskHiddenValues(strings.TrimSuffix(string(line), "\r"), w.hiddenValues))
}

// maskHiddenValues replaces secret and sensitive values in a line of job output
func maskHiddenValues(line string, hiddenValues []string) string {
	for _, v := range hiddenValues {
		// Replacing an empty value would insert the mask between every character
		if v == "" {
			continue
		}
		line = strings.ReplaceAll(line, v, "****")
	}
	return line
}

// executeScript runs a job's script in a folder of its own, which is the script's working
// directory and holds the uploaded file, if any, as "file". The folder is removed when the
// script ends.
func executeScript(ctx context.Context, script string, runID int, environmentVariables []string, hiddenValues []string, fileBytes []byte) (int, error) {
	// Create directory to execute script in, the script has the project's secrets written into it
	dir, err := filepath.Abs(fmt.Sprintf("tmp/janus/%d", runID))
	if err != nil {
		return 1, fmt.Errorf("failed to find the run directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return 1, fmt.Errorf("failed to create directory: %w", err)
	}
	// Clean up directory however the run ends
	defer os.RemoveAll(dir)
	if fileBytes != nil {
		filePath := fmt.Sprintf("%s/file", dir)
		if err := os.WriteFile(filePath, fileBytes, 0600); err != nil {
			return 1, fmt.Errorf("failed to write script file: %w", err)
		}
	}
	// save the script file
	scriptPath := fmt.Sprintf("%s/script.sh", dir)
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		return 1, fmt.Errorf("failed to write script file: %w", err)
	}
	// Create command with interpreter
	cmd := exec.CommandContext(ctx, scriptPath)
	// The script starts in its own folder, so it finds the uploaded file as ./file
	cmd.Dir = dir
	// Set env variables
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, environmentVariables...)
	// The server's own PWD would point the script at the wrong folder
	cmd.Env = append(cmd.Env, "PWD="+dir)
	// Run the script in its own process group so a timeout stops everything it started, not just the shell
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// Don't wait forever on output from a process the script left behind
	cmd.WaitDelay = processExitGrace
	// stdout and stderr share one writer so their lines stay in the order they were written
	output := &jobOutputWriter{runID: runID, hiddenValues: hiddenValues}
	cmd.Stdout = output
	cmd.Stderr = output

	if err := cmd.Start(); err != nil {
		// A run cancelled before its script started is a cancellation, not a failure to start
		if ctx.Err() != nil {
			return 1, context.Cause(ctx)
		}
		slog.Error("Failed to start command", "error", err)
		return 1, fmt.Errorf("failed to start command: %w", err)
	}
	// Wait returns once the script has exited and all of its output has been read
	cmdErr := cmd.Wait()
	output.Flush()

	if ctx.Err() != nil {
		// The cause tells a timeout apart from a person cancelling the run
		cause := context.Cause(ctx)
		slog.Warn("Command stopped before it finished", "error", cause)
		return 1, cause
	}
	// The script itself finished, a background process it left running still held the output open
	if errors.Is(cmdErr, exec.ErrWaitDelay) {
		cmdErr = nil
	}
	if cmdErr != nil {
		slog.Error("Command failed", "error", cmdErr)
		return 1, fmt.Errorf("command failed: %w", cmdErr)
	}
	return 0, nil
}
