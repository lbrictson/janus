# AI Agents (MCP)

Janus has an [MCP](https://modelcontextprotocol.io) server built in, so an AI assistant such as Claude can find your jobs, run
them, read their output, and create or delete jobs for you.

The server is at `/mcp` on your Janus instance, for example `https://your-janus-instance/mcp`.  You can copy the exact
address from **Connected apps**, under your email address at the bottom of the sidebar.

An assistant acts as you.  It sees the projects you are a member of and follows the same
[permissions](user-management/user-permissions.md) as the web UI: it can never do something you could not do yourself.

## Connecting an assistant

Add the MCP server address to the assistant.  In Claude Code:

```bash
claude mcp add --transport http janus https://your-janus-instance/mcp
```

The first time the assistant uses the server it opens Janus in your browser.  Sign in the way you normally do (password or
single sign-on), check the name of the app and where it will send you back to, and choose **Allow**.

For this to work the assistant has to be able to reach Janus.  An assistant running on your own computer, such as Claude
Code, only needs what your browser needs.  An assistant that runs as a hosted service connects from that service's
servers, so Janus has to be reachable from the internet over HTTPS.

`JANUS_URL` must be set to the address people use to reach Janus.  It is what the sign in addresses are built from.

### With an API key instead

A script or an assistant that cannot open a browser can send your [API key](api.md#authentication) instead of signing in,
in the `X-API-Key` header:

```bash
claude mcp add --transport http janus https://your-janus-instance/mcp --header "X-API-Key: $JANUS_API_KEY"
```

## What an assistant can do

| Tool            | What it does                                                               | Who can use it        |
|-----------------|----------------------------------------------------------------------------|-----------------------|
| `list_projects` | Lists the projects you are a member of                                     | Everyone              |
| `list_jobs`     | Lists the jobs in a project, with their arguments                          | Members of the project |
| `get_job`       | Shows one job.  Includes the script if you can edit the project            | Members of the project |
| `run_job`       | Starts a run and waits up to 45 seconds for it to finish                   | Members of the project |
| `get_run`       | Shows a run with its output, optionally waiting for it to finish           | Members of the project |
| `list_runs`     | Lists a job's recent runs                                                  | Members of the project |
| `cancel_run`    | Stops a run in progress                                                    | Members of the project |
| `create_job`    | Creates a job: script, arguments, timeout and schedule                     | Editors of the project |
| `update_job`    | Changes a job.  Only what the assistant names is changed                   | Editors of the project |
| `delete_job`    | Deletes a job with its run history, versions, schedule and webhooks        | Editors of the project |

Things to know:

- A job, run or project you are not a member of is reported as not found.
- A long output is cut to its last 100,000 characters, the run's page in the web UI has all of it.
- A job that [needs a file](understanding-jobs/advanced-settings.md) cannot be run by an assistant.  Use the web UI or the
  [REST API](api.md#jobs-that-need-a-file).
- Jobs are created without notifications.  Add them from the job's edit page.  Changing a job leaves its notifications
  and its file setting as they are.
- Every change to a job is kept as a [version](understanding-jobs/versioning.md), with your name on it, that you can
  restore from the web UI.
- The hidden default of a sensitive argument is never shown to an assistant, and stays as it is when the assistant
  changes the job's other arguments.
- Secrets, webhooks, users and project settings are not available to assistants.

Deleting a job cannot be undone.  Assistants are told to check with you first, and most will ask you to approve the
tool call, but the decision to allow it is yours.

## Seeing and removing access

**Connected apps** lists every app you have allowed, when you connected it and when it was last used.  **Disconnect**
takes its access away immediately.

Everything an assistant changes is written to the [audit log](user-management/audit-log.md) under your name, marked
`MCP` and with the name of the app it came through.  Connecting and disconnecting an app is recorded too.

Deleting a user disconnects all of their apps.

## How signing in works

This section is for administrators who want to know what the server exposes.

Janus acts as its own OAuth 2.1 authorization server, following the MCP authorization specification.

| Address                                      | Purpose                                                  |
|----------------------------------------------|----------------------------------------------------------|
| `/.well-known/oauth-protected-resource`      | Tells a client which server issues tokens for `/mcp`     |
| `/.well-known/oauth-authorization-server`    | Lists the addresses below and what is supported          |
| `/oauth/authorize`                           | The page where you approve an app                        |
| `/oauth/token`                               | Where an app exchanges your approval for tokens          |
| `/oauth/register`                            | Where an app registers itself                            |

- **Apps have no password of their own.**  They prove themselves with PKCE, and an approval can only be sent to an address
  the app registered: an HTTPS address, or a program on your own computer.
- **An app names itself in one of two ways.**  It gives the web address of a document that describes it, which shows on the
  approval page as *published at* that address.  Or it registers itself, in which case its name is whatever it chose and the
  approval page says so.
- **Access tokens last an hour.**  An app gets a new one with its refresh token, which is replaced every time it is used and
  expires after 30 days without use.  If an old refresh token is ever used again the app is disconnected, because it means
  the token was copied.
- **Only hashes of tokens are stored.**
- **Registration is open to anyone who can reach Janus**, as the specification intends.  It is limited to 10 registrations
  per address in quick succession, registered apps that nobody uses are removed after 90 days, and registering an app gives
  it no access until a signed in user approves it.
- **Janus fetches an app's description document** when a signed in user is asked to approve it.  It will not fetch from
  addresses inside your own network.

To turn all of this off, including the `/mcp` endpoint, set `JANUS_DISABLE_MCP=true`.
