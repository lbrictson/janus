# Discord

Janus can send notifications to Discord channels.  To enable Discord notifications, you will need to create a Discord webhook and configure Janus to use it.

Create a new Discord channel at `/notifications`

## Configuration

| Config Item | Explanation |
|-------------|-------------|
| Webhook URL | The URL of the Discord webhook |

## What the message says

The message names the job, its project and the status of the run, and links to the run's full output.  It also says who
triggered the run and, once the run has ended, how long it took and its exit code.  When a run failed or was cancelled the
last lines of its output are included as a code block, see [what a notification says](../understanding-jobs/notifications.md#what-a-notification-says).

## Notes

You can learn more about Discord webhooks [here](https://support.discord.com/hc/en-us/articles/228383668-Intro-to-Webhooks).