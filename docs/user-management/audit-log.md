# Audit Log

The audit log records what people do in Janus: who did it, when, from where and to what.  It is available to admins at
`/audit`, or from **Audit log** in the sidebar.

## What is recorded

| Area                  | Actions                                                                                      |
|-----------------------|----------------------------------------------------------------------------------------------|
| Signing in            | Successful sign in (password or single sign-on), failed sign in to an existing account      |
| Jobs                  | Run, cancel a run, create, edit, delete, restore a version                                  |
| Projects              | Create, edit, delete                                                                         |
| Secrets               | Add, delete                                                                                  |
| Inbound webhooks      | Create, delete                                                                               |
| Notification channels | Create, edit, enable, disable, delete                                                        |
| Users                 | Create, delete, change role, reset password, change project access, change own password, regenerate API key |
| Settings              | Data retention, email (SMTP), job settings, security                                         |
| Connected apps        | Connect an app (approve an AI assistant), disconnect an app                                  |

Each entry has the time, the person, whether they used the web UI, an API key or an AI assistant (MCP), their IP address, the thing the action was
about and a short detail such as `Started run #42` or `Access changed from no access to run jobs`.

Actions made through the [REST API](../api.md) are recorded the same way as actions in the web UI.
So are actions an AI assistant makes through the [MCP server](../mcp.md), with the name of the app it came through in the detail.

## What is not recorded

- **Scheduled and webhook runs.**  Nobody started them.  They are in each job's run history with the trigger `Scheduler` or
  `Inbound Webhook`.
- **Secret values, passwords, API keys and scripts.**  An entry says that a secret was added or that a job's script changed,
  never what the value or the script was.  Job versions keep the script history.
- **Sign in attempts for email addresses that have no account.**  They are in the server log and the
  `janus_login_failures_total` metric.

## Finding entries

The page can be filtered by person, action, a piece of text (job, project or detail) and a date range.  Filters are part of
the page's address, so a filtered view can be bookmarked or shared with another admin.

Entries keep the names of the user, job and project they refer to, so they still read correctly after any of those has been
deleted.

## Retention

Audit log entries are kept until they are removed from the database.  The run history retention setting does not apply to
them.

If Janus runs behind a reverse proxy, the IP address is taken from the proxy's `X-Forwarded-For` or `X-Real-IP` header.
