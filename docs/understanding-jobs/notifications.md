# Notifications

Job notifications are a great way to keep users informed without needing to visit Janus itself.  

Janus sends notifications optionally at three points in the lifecycle of a job:

1. When a job starts
2. When a job completes successfully
3. When a job fails

Each notification case above can have as many notification channels attached to it as you like.

## What a notification says

Every notification names the job, its project and the status of the run, and links to the run's full output.  It also says:

| Detail          | Example                          | Included                                   |
|-----------------|----------------------------------|--------------------------------------------|
| Triggered by    | `pat@example.com via Web UI`     | Always                                     |
| Duration        | `2.4s`                           | Once the run has ended                     |
| Exit code       | `1`                              | Once the run has ended                     |
| Cancelled by    | `sam@example.com`                | When a person cancelled the run            |
| Last lines of output | The final 15 lines, at most 1500 characters | When the run failed or was cancelled |

The trigger is one of `Web UI`, `API`, `Scheduler` or `Inbound Webhook`.  For scheduled and webhook runs the person is `SYSTEM`.

The last lines of output are there so that a failure can often be understood without opening Janus.  Secrets and sensitive
arguments are masked in them exactly as they are in the run's output.  A successful run's output is never included.  Text
messages (Twilio) leave the output out to stay short.

The exit code is `0` for a run that succeeded and `1` for one that did not, it is not the script's own exit status.

## Notes

Failure notifications are sent for the following reasons:

1. The job script exits with a non-zero status code.
2. The job script times out.
3. Max concurrent runs is reached.
4. Job doesn't allow concurrent runs and another run is triggered while the job is already running.
5. A person [cancels the run](cancelling-runs.md).  The status in the notification is `Cancelled` rather than `Failure`.