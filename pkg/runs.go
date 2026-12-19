package pkg

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/schema"
)

// Triggers recorded on a run, they say how it was started
const (
	triggerWebUI = "Web UI"
	triggerAPI   = "API"
)

// datetimeLayouts are the forms a datetime argument may take. Browsers leave the seconds
// off a datetime-local input unless they were typed.
var datetimeLayouts = []string{"2006-01-02T15:04", "2006-01-02T15:04:05", time.RFC3339}

// validateArgumentValue checks a value against what the job's author allowed for the argument.
// The value itself is never put in the error, it may be sensitive.
func validateArgumentValue(arg schema.JobArgument, value string) error {
	if len(arg.AllowedValues) > 0 {
		for _, allowed := range arg.AllowedValues {
			if allowed == value {
				return nil
			}
		}
		return fmt.Errorf("Argument %s must be one of: %s", arg.Name, strings.Join(arg.AllowedValues, ", "))
	}
	switch arg.Type {
	case "number":
		n, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("Argument %s must be a number", arg.Name)
		}
	case "date":
		if _, err := time.Parse("2006-01-02", value); err != nil {
			return fmt.Errorf("Argument %s must be a date in the form YYYY-MM-DD", arg.Name)
		}
	case "datetime":
		for _, layout := range datetimeLayouts {
			if _, err := time.Parse(layout, value); err == nil {
				return nil
			}
		}
		return fmt.Errorf("Argument %s must be a date and time in the form YYYY-MM-DDTHH:MM", arg.Name)
	}
	return nil
}

// resolveRunArguments turns the values a person or API caller supplied into the arguments
// a run starts with. An argument that was left out or left empty takes its default, and
// every value has to pass validateArgumentValue. Values for arguments the job does not
// have are refused rather than dropped, so a misspelled name is noticed.
func resolveRunArguments(arguments []schema.JobArgument, provided map[string]string) ([]JobRuntimeArg, error) {
	known := make(map[string]bool, len(arguments))
	resolved := make([]JobRuntimeArg, 0, len(arguments))
	for _, arg := range arguments {
		known[arg.Name] = true
		value := provided[arg.Name]
		if value == "" {
			value = arg.DefaultValue
		}
		if value == "" {
			return nil, fmt.Errorf("Argument %s is required", arg.Name)
		}
		if err := validateArgumentValue(arg, value); err != nil {
			return nil, err
		}
		resolved = append(resolved, JobRuntimeArg{
			Name:      arg.Name,
			Value:     value,
			Sensitive: arg.Sensitive,
		})
	}
	unknown := []string{}
	for name := range provided {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("This job has no argument named %s", strings.Join(unknown, ", "))
	}
	return resolved, nil
}

// runRequest is a run a person asked for, from the web UI or the API
type runRequest struct {
	Trigger    string
	ActorEmail string
	ActorID    int
	Arguments  []JobRuntimeArg
	File       []byte
}

// startRun records a new run of a job and starts it in the background. The job must have
// been loaded with its project. The returned history is the run's record, still "running".
func startRun(db *ent.Client, config Config, j *ent.Job, req runRequest) (*ent.JobHistory, error) {
	history, err := db.JobHistory.Create().
		SetJob(j).
		SetProject(j.Edges.Project).
		SetTrigger(req.Trigger).
		SetStatus("running").
		SetCreatedAt(time.Now()).
		SetWasSuccessful(false).
		SetDurationMs(0).
		SetExitCode(0).
		SetTriggeredByEmail(req.ActorEmail).
		SetTriggeredByID(req.ActorID).
		Save(context.Background())
	if err != nil {
		return nil, err
	}
	go runJob(db, j, history, req.Arguments, req.File, config)
	return history, nil
}

// cancelWait is how long a cancel request waits for the run to record that it stopped,
// so the page or API response that follows shows the run as cancelled
const cancelWait = 3 * time.Second

// waitForRunToEnd returns once the run's record is no longer "running", or after timeout.
// It reads the record rather than the in-memory state because a run writes its result
// before it sends its notifications, and those can take a while.
func waitForRunToEnd(db *ent.Client, historyID int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		h, err := db.JobHistory.Get(context.Background(), historyID)
		if err != nil || h.Status != "running" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}
