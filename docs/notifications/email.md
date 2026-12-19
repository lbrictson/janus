# Email

Janus sends email notifications using the SMTP protocol.  To enable email notifications, you will need to configure Janus with your SMTP server settings in the admin configuration.  
Changing the SMTP settings requires the global admin permission.

Create a new Email channel at `/notifications`

## Configuration

| Config Item  | Explanation                                                                   |
|--------------|-------------------------------------------------------------------------------|
| From Address | The address to place in the from field                                        |
| To Addresses | One or more email addresses to send notifications to.  A new line per address |

## What the email says

The email names the job, its project and the status of the run, and has a button that opens the run's full output.  It
lists who triggered the run and, once the run has ended, how long it took and its exit code.  When a run failed or was
cancelled the last lines of its output are included, see [what a notification says](../understanding-jobs/notifications.md#what-a-notification-says).

## Notes

Ensure your SMTP server is configured for DKIM and SPF to prevent emails from being marked as spam.