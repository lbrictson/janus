# REST API

Janus has a REST API for working with projects, jobs and runs from other tools: start a job from a CI pipeline, wait for it
to finish, read its output, cancel it.

## Authentication

Every request needs an API key in the `X-API-Key` header.

Each user has their own API key.  Find or regenerate yours under your email address at the bottom of the sidebar, then
**API key**.  Job and run requests made with your key can do what you can do, no more: they follow the same
[permissions](user-management/user-permissions.md) as the web UI.  The two project read endpoints are the exception, see
[Projects](#projects).

```bash
curl -H "X-API-Key: $JANUS_API_KEY" https://your-janus-instance/api/v1/project
```

| Status | Meaning                                                                                     |
|--------|---------------------------------------------------------------------------------------------|
| 401    | The API key is missing or not valid                                                         |
| 403    | The request needs the admin role                                                            |
| 404    | The job or run does not exist, or you are not a member of its project                       |

Errors are JSON with a message: `{"error": "job not found"}`.

Running and cancelling through the API is written to the [audit log](user-management/audit-log.md) under the key's owner.

## Jobs

Job and run endpoints are open to every member of the job's project.  A job's script is never returned.

### List the jobs in a project

`GET /api/v1/project/{project id}/job`

Returns the project's jobs in name order, each in the form shown below.

### Get a job

`GET /api/v1/job/{job id}`

```json
{
  "id": 12,
  "project_id": 3,
  "name": "restart-service",
  "description": "Restarts a service in the chosen environment",
  "arguments": [
    {
      "name": "ENVIRONMENT",
      "type": "string",
      "allowed_values": ["staging", "production"],
      "default_value": "staging",
      "has_default": true,
      "sensitive": false
    },
    {
      "name": "TOKEN",
      "type": "string",
      "allowed_values": [],
      "default_value": "",
      "has_default": true,
      "sensitive": true
    }
  ],
  "requires_file_upload": false,
  "timeout_seconds": 600,
  "allow_concurrent_runs": false,
  "cron_schedule": "0 6 * * *",
  "schedule_enabled": true,
  "schedule_timezone": "America/Chicago"
}
```

The default value of a sensitive argument is not returned.  `has_default` says whether it has one, which is what decides
whether you have to supply a value.  An empty `schedule_timezone` means the schedule uses the server's time zone.

### Run a job

`POST /api/v1/job/{job id}/run`

The body is optional JSON with the values for the job's arguments:

```bash
curl -X POST https://your-janus-instance/api/v1/job/12/run \
  -H "X-API-Key: $JANUS_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"arguments": {"ENVIRONMENT": "production"}}'
```

- An argument you leave out takes its default value.
- An argument without a default has to be supplied.
- Every value is [validated](understanding-jobs/arguments.md#validation) the same way as in the run form.
- Naming an argument the job does not have is an error, so a misspelled name is not silently ignored.

The response is `202 Accepted` with the new [run](#the-run-object) as soon as it has started.  It does not wait for the run
to finish: poll [Get a run](#get-a-run) until its `status` is no longer `running`.

| Status | Meaning                                                                                          |
|--------|--------------------------------------------------------------------------------------------------|
| 202    | The run has started                                                                              |
| 400    | An argument value was refused, the body is not valid, or the file is missing or not expected     |

#### Jobs that need a file

A job whose `requires_file_upload` is `true` is run with a `multipart/form-data` body instead of JSON.  Send the file in a
part named `file`, and the argument values, if any, as the same JSON object in a part named `arguments`:

```bash
curl -X POST https://your-janus-instance/api/v1/job/14/run \
  -H "X-API-Key: $JANUS_API_KEY" \
  -F "file=@orders.csv" \
  --form-string 'arguments={"TABLE": "orders"}'
```

- The file is saved for the run the same way as one uploaded in the run form, see
  [Require File Upload](understanding-jobs/advanced-settings.md#require-file-upload).
- Leaving out `file` for a job that needs one, or sending one to a job that does not, is a `400`.
- Any part other than `file` and `arguments` is refused, so a misspelled name is noticed.
- `--form-string` keeps curl from reading a value that starts with `@` or `<` as a file name.

A run that starts but cannot go ahead, because the job is already running and does not allow concurrent runs or because
the server is at its limit of concurrent jobs, is still answered with `202`.  It then ends straight away with the status
`failed` and the reason as its output.

### List the runs of a job

`GET /api/v1/job/{job id}/run`

Returns the job's runs, newest first, without their output.  `?limit=` sets how many, from 1 to 100.  The default is 20.

## Runs

### The run object

```json
{
  "id": 871,
  "job_id": 12,
  "project_id": 3,
  "status": "success",
  "trigger": "API",
  "triggered_by": "pat@example.com",
  "started_at": "2026-03-10T14:02:11.482Z",
  "duration_ms": 2410,
  "exit_code": 0,
  "parameters": [
    {"name": "ENVIRONMENT", "value": "production", "sensitive": false},
    {"name": "TOKEN", "value": "****", "sensitive": true}
  ],
  "output": "restarting api in production\ndone",
  "url": "https://your-janus-instance/projects/3/jobs/12/run/871"
}
```

| Field        | Explanation                                                                                         |
|--------------|-----------------------------------------------------------------------------------------------------|
| status       | `running`, `success`, `failed` or `cancelled`                                                       |
| trigger      | How the run was started: `Web UI`, `API`, `Scheduler` or `Inbound Webhook`                          |
| triggered_by | Email of the person who started it, `SYSTEM` for scheduled and webhook runs                         |
| duration_ms  | How long the run took.  `0` while it is running                                                     |
| exit_code    | `0` for a run that succeeded, `1` for one that did not.  `0` while it is running                    |
| parameters   | The argument values the run was started with.  Sensitive values are masked                          |
| output       | Only present on [Get a run](#get-a-run) and [Cancel a run](#cancel-a-run)                           |
| url          | Link to the run in the web UI                                                                       |

### Get a run

`GET /api/v1/run/{run id}`

Returns the run with its output.  While the run is in progress, `output` is what it has printed so far, so polling this
endpoint follows the run live.  Secrets and sensitive arguments are masked in the output.

A script that waits for a run to finish:

```bash
RUN_ID=$(curl -s -X POST "$JANUS/api/v1/job/12/run" -H "X-API-Key: $JANUS_API_KEY" | jq -r '.id')
while true; do
  STATUS=$(curl -s "$JANUS/api/v1/run/$RUN_ID" -H "X-API-Key: $JANUS_API_KEY" | jq -r '.status')
  [ "$STATUS" != "running" ] && break
  sleep 2
done
echo "Run $RUN_ID ended with status $STATUS"
[ "$STATUS" = "success" ]
```

### Cancel a run

`POST /api/v1/run/{run id}/cancel`

Stops a run that is in progress, see [Cancelling a Run](understanding-jobs/cancelling-runs.md).  Any member of the job's
project can cancel a run, whoever started it.

The response is the run as it stands once it has stopped, normally with the status `cancelled`.

| Status | Meaning                                                                    |
|--------|----------------------------------------------------------------------------|
| 200    | The run was cancelled                                                      |
| 409    | The run is not in progress, the message says what its status is            |

## Projects

### List projects

`GET /api/v1/project`

```json
[
  {
    "id": 3,
    "name": "ops",
    "description": "Operations jobs",
    "number_of_jobs": 4,
    "editors": [{"id": 1, "email": "pat@example.com", "has_global_admin_permissions": true}],
    "users": [{"id": 7, "email": "sam@example.com", "has_global_admin_permissions": false}]
  }
]
```

`editors` are the users who can run and edit the project's jobs, `users` those who can run them.

This returns every project with its members to any valid API key, whether or not the key's owner is a member of the
project.  The same goes for [Get a project](#get-a-project).

### Get a project

`GET /api/v1/project/{project id}`

### Create a project

`POST /api/v1/project`  (admin role)

```json
{"name": "ops", "description": "Operations jobs"}
```

### Update a project

`PUT /api/v1/project/{project id}`  (admin role)

```json
{"name": "ops", "description": "Operations and maintenance jobs"}
```

### Delete a project

`DELETE /api/v1/project/{project id}`  (admin role)

Deletes the project with its jobs, run history, schedules, inbound webhooks and secrets.
