# Cancelling a Run

A run that is in progress can be stopped before it finishes.

## How to cancel

Open the run (the job's page shows the latest one) and press **Cancel run** next to its live output.  The button is only
there while the run is in progress.

Anyone who can run the job can cancel its runs, including runs started by someone else, by the scheduler or by a webhook.

A run can also be cancelled through the [REST API](../api.md#cancel-a-run).

## What happens

1. The script and every process it started are killed straight away.  The script is not given a chance to clean up, so
   whatever it had already done stays done.
2. The run is recorded with the status **Cancelled**, the output it produced up to that point and a last line saying who
   cancelled it.
3. The job's [failure notification channels](notifications.md) are notified with the status `Cancelled`.
4. The cancellation is written to the [audit log](../user-management/audit-log.md).

A cancelled run is not counted as a failed run on the dashboard, and it is counted by the `janus_total_job_cancellations`
metric rather than `janus_total_job_failures`.

## Things to know

- Cancelling does not undo anything.  If the script was half way through a change, the change is half made.
- A job that does not allow concurrent runs can be started again as soon as the cancelled run has stopped.
- A script that needs to clean up after itself cannot rely on a `trap`: the processes are killed, not asked to stop.
