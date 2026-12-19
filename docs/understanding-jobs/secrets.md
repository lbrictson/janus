# Secrets

Secrets are always scoped to the project level, you cannot share secrets across projects.

## Creating/Editing a Secret

Inside the project there is a "Secrets" button along the top table border.  Secrets have a name and value.

Only users with the global [admin role](../user-management/user-roles.md) can add, view and delete secrets.  Editors of a
project use its secrets in their scripts by name without being able to see the values on the Secrets page.  Bear in mind
that anyone who can edit a job in the project can write a script that uses a secret.

Adding and deleting a secret is written to the [audit log](../user-management/audit-log.md), without its value.

## Using a Secret

Secrets are available to jobs as environment variables.  They are prefixed with `JANUS_SECRET_` and are always uppercased.

Example:  If you have a secret called `API_KEY`, you can access it in your script as `$JANUS_SECRET_API_KEY`.

```bash
#!/bin/bash
echo "Hello, $JANUS_SECRET_API_KEY!"
# Interpolated syntax is also available
echo "Hello, {{JANUS_SECRET_API_KEY}}!"
```

Secrets are always masked when being output into logs and the history UI.

