# Slack

Janus can post notifications to Slack channels.  To enable Slack notifications, you will need to create a Slack webhook and configure Janus to use it.

Create a new Slack channel at `/notifications`

## Configuration

| Config Item | Explanation                  |
|-------------|------------------------------|
| Webhook URL | The URL of the Slack webhook |

## What the message says

The message names the job, its project and the status of the run, and links to the run's full output.  It also says who
triggered the run and, once the run has ended, how long it took and its exit code.  When a run failed or was cancelled the
last lines of its output are included as a code block, see [what a notification says](../understanding-jobs/notifications.md#what-a-notification-says).

## Notes

You can learn more about Slack webhooks [here](https://api.slack.com/messaging/webhooks).