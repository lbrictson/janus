# Webhooks (Outbound Notifications)

Janus supports sending notifications as webhooks to external targets when jobs start, succeed, or fail. The webhook is JSON formatted and sent as a POST request.

## Configuration

| Config Item | Explanation                                                                                                                             |
|-------------|-----------------------------------------------------------------------------------------------------------------------------------------|
| Webhook URL | The URL of the webhook                                                                                                                  |
 | Headers | A list of headers to send with the request.  Headers are defined in JSON as pairs like: `{"x-api-key": "my api key", "user": "my-user"}` |

## Schema

```json
{
  "JobName": "nightly-backup",
  "JobID": 12,
  "ProjectName": "ops",
  "JobStatus": "Failure",
  "JobDurationMS": "2.41s",
  "HistoryLink": "https://janus.example.com/projects/3/jobs/12/run/871",
  "RunID": 871,
  "Trigger": "Scheduler",
  "TriggeredBy": "SYSTEM",
  "ExitCode": 1,
  "OutputTail": "copying files\ndisk full\n\nError: command failed: exit status 3"
}
```

| Field         | Explanation                                                                                              |
|---------------|----------------------------------------------------------------------------------------------------------|
| JobName       | Name of the job                                                                                          |
| JobID         | ID of the job                                                                                            |
| ProjectName   | Name of the project the job is in                                                                        |
| JobStatus     | `Starting`, `Success`, `Failure`, `Cancelled`, or `Testing` for a test notification                      |
| JobDurationMS | How long the run took, as text such as `2.41s`.  `0ms` when the run is starting                          |
| HistoryLink   | Link to the run in Janus                                                                                 |
| RunID         | ID of the run                                                                                            |
| Trigger       | How the run was started: `Web UI`, `API`, `Scheduler` or `Inbound Webhook`                               |
| TriggeredBy   | Email of the person who started the run, `SYSTEM` for scheduled and webhook runs                         |
| ExitCode      | `0` for a run that succeeded, `1` for one that did not.  `0` while the run is starting                   |
| OutputTail    | The last lines of the run's output.  Only present when the run failed or was cancelled                   |
| CancelledBy   | Email of the person who cancelled the run.  Only present when the run was cancelled                      |

Fields may be added in later versions, so a receiver should ignore fields it does not know.

## Notes

If your target URL has HTTPS Janus will fail to send the webhook if the certificate is not valid.