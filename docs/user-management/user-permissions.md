# User Permissions

User permissions are what grant users access to a particular project.  Users can only access projects that they have an assigned
permission to.

There are three levels of access to a project.  They are set per user at `/users` by an admin.

| Access            | Label on the user page | Run jobs and cancel runs | See run history and output | Create, edit and delete jobs | See job scripts and versions |
|-------------------|------------------------|--------------------------|----------------------------|------------------------------|------------------------------|
| Editor            | Run and edit jobs      | Yes                      | Yes                        | Yes                          | Yes                          |
| User              | Run jobs               | Yes                      | Yes                        | No                           | No                           |
| No Access         | No access              | No                       | No                         | No                           | No                           |

## Editor

Editors have full access to the jobs in the project.  They can create, edit and delete jobs, restore earlier versions of a job,
run jobs, cancel runs and view run history.

## User

Users can run a job but not view or edit its script.  They fill in the job's arguments, start it, watch its output as it
executes, cancel it if needed and look at historical runs.  Users cannot create, edit or delete jobs.

The values a user enters for a job's arguments are checked by the server against what the job's author allowed, see
[Arguments](../understanding-jobs/arguments.md).

## No Access

Users with no access cannot access the project at all.

## What needs the admin role

Project access does not cover everything in a project.  These are only available to users with the global
[admin role](user-roles.md), whatever their access to the project:

- Creating, renaming and deleting projects
- Adding, viewing and deleting a project's secrets
- Creating and deleting inbound webhooks
- Changing who has access to a project