package pkg

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lbrictson/janus/ent"
	"github.com/lbrictson/janus/ent/job"
	"github.com/lbrictson/janus/ent/jobhistory"
)

// Run with -race: job goroutines append output while HTTP handlers read it
func TestJobOutputConcurrentAccess(t *testing.T) {
	const jobs = 8
	const lines = 200
	var wg sync.WaitGroup
	for id := 1; id <= jobs; id++ {
		startJobOutput(id)
		wg.Add(2)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < lines; i++ {
				appendJobOutput(id, "line")
			}
		}(id)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < lines; i++ {
				getJobOutput(id)
			}
		}(id)
	}
	wg.Wait()
	for id := 1; id <= jobs; id++ {
		output, ok := getJobOutput(id)
		if !ok {
			t.Fatalf("job %d output missing", id)
		}
		if got := len(strings.Split(output, "\n")); got != lines {
			t.Errorf("job %d has %d lines, want %d", id, got, lines)
		}
		removeJobOutput(id)
		if _, ok := getJobOutput(id); ok {
			t.Errorf("job %d output should be gone after removal", id)
		}
	}
}

// runScriptForTest runs a script the way a job would, from a scratch working directory
func runScriptForTest(t *testing.T, runID int, timeout time.Duration, script string, hidden []string) (string, error) {
	t.Helper()
	t.Chdir(t.TempDir())
	startJobOutput(runID)
	t.Cleanup(func() { removeJobOutput(runID) })
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var err error
	within(t, timeout+processExitGrace+10*time.Second, "executeScript", func() {
		_, err = executeScript(ctx, script, runID, nil, hidden, nil)
	})
	output, _ := getJobOutput(runID)
	return output, err
}

// A script used to start in the server's working directory, so "cat file" did not find
// the uploaded file. It starts in its own run folder, which holds the file and is removed
// when the run ends.
func TestExecuteScriptRunsInItsOwnFolder(t *testing.T) {
	serverDir := t.TempDir()
	t.Chdir(serverDir)
	const runID = 910010
	startJobOutput(runID)
	t.Cleanup(func() { removeJobOutput(runID) })
	script := "#!/bin/bash\npwd -P\necho \"$PWD\"\ncat file\n"
	if _, err := executeScript(context.Background(), script, runID, nil, nil, []byte("uploaded")); err != nil {
		t.Fatal(err)
	}
	output, _ := getJobOutput(runID)
	physicalServerDir, err := filepath.EvalSymlinks(serverDir)
	if err != nil {
		t.Fatal(err)
	}
	runDir, err := filepath.Abs(filepath.Join("tmp", "janus", strconv.Itoa(runID)))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(physicalServerDir, "tmp", "janus", strconv.Itoa(runID)) + "\n" + runDir + "\nuploaded"
	if output != want {
		t.Errorf("output = %q, want %q", output, want)
	}
	if _, err := os.Stat(filepath.Join(serverDir, "tmp", "janus", strconv.Itoa(runID))); !os.IsNotExist(err) {
		t.Errorf("run folder still exists after the run, stat err = %v", err)
	}
}

// A script that is still printing when it times out used to leave the run stuck forever
func TestExecuteScriptTimeoutWhileProducingOutput(t *testing.T) {
	_, err := runScriptForTest(t, 910001, 1*time.Second, "#!/bin/bash\nyes\n", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

// A single line longer than 64KB used to stall the script until it timed out
func TestExecuteScriptVeryLongLine(t *testing.T) {
	const lineLength = 200000
	script := "#!/bin/bash\nhead -c 200000 /dev/zero | tr '\\0' 'a'\necho\necho after-long-line\n"
	start := time.Now()
	output, err := runScriptForTest(t, 910002, 20*time.Second, script, nil)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("script took %v, it should not wait for the timeout", elapsed)
	}
	lines := strings.Split(output, "\n")
	if len(lines) != 2 || len(lines[0]) != lineLength || lines[1] != "after-long-line" {
		t.Errorf("got %d lines, first is %d characters; want the %d character line followed by after-long-line", len(lines), len(lines[0]), lineLength)
	}
}

// A timeout has to stop the processes the script started, not only the shell
func TestExecuteScriptTimeoutStopsChildProcesses(t *testing.T) {
	output, err := runScriptForTest(t, 910003, 1*time.Second, "#!/bin/bash\nsleep 300 &\necho $!\nwait\n", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(output))
	if convErr != nil {
		t.Fatalf("could not read the child's pid from output %q", output)
	}
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("child process %d is still running after the timeout", pid)
}

func TestExecuteScriptKeepsOutputOrderAndMasksSecrets(t *testing.T) {
	script := "#!/bin/bash\necho one\necho two >&2\necho token=s3cret\nprintf 'no trailing newline'\n"
	output, err := runScriptForTest(t, 910004, 20*time.Second, script, []string{"s3cret"})
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	want := "one\ntwo\ntoken=****\nno trailing newline"
	if output != want {
		t.Errorf("output = %q, want %q", output, want)
	}
}

func TestExecuteScriptReportsFailure(t *testing.T) {
	_, err := runScriptForTest(t, 910005, 20*time.Second, "#!/bin/bash\nexit 3\n", nil)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want a command failure", err)
	}
}

// An empty secret or sensitive argument used to put the mask between every character
func TestMaskHiddenValuesSkipsEmptyValues(t *testing.T) {
	got := maskHiddenValues("hello hunter2", []string{"", "hunter2"})
	if want := "hello ****"; got != want {
		t.Errorf("maskHiddenValues = %q, want %q", got, want)
	}
}

// A job that points at a deleted or disabled notification channel must still run
func TestRunJobIgnoresMissingAndDisabledNotificationChannels(t *testing.T) {
	client := openSeededTestDB(t, "runjobchannels")
	ctx := context.Background()
	t.Chdir(t.TempDir())
	disabled := client.NotificationChannel.Create().SetName("off").SetType("slack").SetEnabled(false).SaveX(ctx)
	j := createTestJob(t, client, "notifier")
	j = client.Job.UpdateOne(j).
		SetNotifyOnStartChannelIds([]int{424242, disabled.ID}).
		SetNotifyOnSuccessChannelIds([]int{424242, disabled.ID}).
		SetNotifyOnFailureChannelIds([]int{424242, disabled.ID}).
		SaveX(ctx)
	j = client.Job.Query().WithProject().Where(job.IDEQ(j.ID)).OnlyX(ctx)
	h := client.JobHistory.Create().SetJob(j).SetProject(j.Edges.Project).SetStatus("running").SetWasSuccessful(false).
		SetDurationMs(0).SetExitCode(0).SetTriggeredByEmail("test").SetTriggeredByID(0).SaveX(ctx)

	if _, err := runJob(client, j, h, nil, nil, Config{}); err != nil {
		t.Fatalf("runJob err = %v, want nil", err)
	}
	h = client.JobHistory.GetX(ctx, h.ID)
	if h.Status != "success" || h.Output != "hello" {
		t.Errorf("history status = %q output = %q, want success with the script's output", h.Status, h.Output)
	}
	if used := client.NotificationChannel.GetX(ctx, disabled.ID); !used.LastUsed.IsZero() {
		t.Errorf("disabled channel was sent a notification")
	}
}

// A run that cannot start must be closed out, not left "running"
func TestRunJobClosesHistoryWhenItCannotStart(t *testing.T) {
	client := openSeededTestDB(t, "runjobabort")
	ctx := context.Background()
	j := createTestJob(t, client, "busy")
	newRun := func() *ent.JobHistory {
		return client.JobHistory.Create().SetJob(j).SetProject(j.Edges.Project).SetStatus("running").SetWasSuccessful(false).
			SetDurationMs(0).SetExitCode(0).SetTriggeredByEmail("test").SetTriggeredByID(0).SaveX(ctx)
	}
	newRun() // an earlier run of the same job that is still going
	second := newRun()

	if _, err := runJob(client, j, second, nil, nil, Config{}); err == nil {
		t.Fatal("runJob err = nil, want an error for a job that does not allow concurrent runs")
	}
	second = client.JobHistory.GetX(ctx, second.ID)
	if second.Status != "failed" {
		t.Errorf("history status = %q, want failed", second.Status)
	}
}

func TestFailInterruptedRuns(t *testing.T) {
	client := openSeededTestDB(t, "interruptedruns")
	ctx := context.Background()
	j := createTestJob(t, client, "interrupted")
	h := client.JobHistory.Create().SetJob(j).SetProject(j.Edges.Project).SetStatus("running").SetWasSuccessful(false).
		SetDurationMs(0).SetExitCode(0).SetTriggeredByEmail("test").SetTriggeredByID(0).SaveX(ctx)

	if err := FailInterruptedRuns(ctx, client); err != nil {
		t.Fatal(err)
	}
	h = client.JobHistory.GetX(ctx, h.ID)
	if h.Status != "failed" || h.WasSuccessful {
		t.Errorf("history status = %q successful = %v, want a failed run", h.Status, h.WasSuccessful)
	}
	if running := client.JobHistory.Query().Where(jobhistory.StatusEQ("running")).CountX(ctx); running != 0 {
		t.Errorf("%d runs are still marked running", running)
	}
}
