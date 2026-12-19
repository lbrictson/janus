# PagerDuty

Janus can integrate with PagerDuty to send notifications when jobs fail.  You create a PagerDuty notification channel per service you wish to trigger in Pagerduty

Create a new PagerDuty channel at `/notifications`

## Configuration

| Config Item     | Explanation                                                 |
|-----------------|-------------------------------------------------------------|
| Integration Key | The integration key from PagerDuty for a particular service |

## What the incident says

Every notification sent to a PagerDuty channel triggers an incident with the severity `critical`, whichever of a job's
notification points the channel is attached to.  Attach it to **failure** only, unless you want to be paged when a job
starts or succeeds.

A run that a person [cancelled](../understanding-jobs/cancelling-runs.md) notifies the failure channels too, so it
triggers an incident with the status `Cancelled`.

The incident's summary names the job, its project and the status.  Its details carry:

| Detail       | Explanation                                                              |
|--------------|--------------------------------------------------------------------------|
| job          | Name of the job                                                          |
| project      | Name of the project the job is in                                        |
| status       | `Starting`, `Success`, `Failure` or `Cancelled`                          |
| duration     | How long the run took                                                    |
| triggered_by | Who started the run and how, such as `pat@example.com via Web UI`        |
| exit_code    | `0` for a run that succeeded, `1` for one that did not                   |
| cancelled_by | Who cancelled the run, when someone did                                  |
| output_tail  | The last lines of the run's output, when the run failed or was cancelled |

The incident also has a **Full output** link to the run in Janus.

## Notes

You can learn more about PagerDuty integration keys [here](https://support.pagerduty.com/docs/services-and-integrations#section-integration-keys).

You must have the Events API V2 integration enabled for your service to use this feature.
