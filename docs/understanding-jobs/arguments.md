# Arguments

Arguments are how you can accept user input, provide default values and restrict the values that can be passed to a job. Janus supports multiple input types to make data entry easier and more accurate.

## Input Types

Janus supports different input types for arguments to provide better user experience and data validation:

| Type | Description | UI Element | Example Use Case |
|------|-------------|------------|------------------|
| `string` | Text input (default) | Text field | Names, descriptions, paths |
| `number` | Numeric values only | Number input | Port numbers, counts, thresholds |
| `date` | Date selection | Date picker | Report dates, cutoff dates |
| `datetime` | Date and time selection | DateTime picker | Scheduled events, timestamps |

The input type decides how the argument is presented in the UI and what the server accepts for it, see
[Validation](#validation).  All values are passed to your script as strings.

### Example: Using Different Input Types

```bash
#!/bin/bash
# Arguments with different types
echo "Name: $JANUS_ARG_NAME"           # string type
echo "Port: $JANUS_ARG_PORT"           # number type  
echo "Report Date: $JANUS_ARG_DATE"    # date type (format: YYYY-MM-DD)
echo "Start Time: $JANUS_ARG_START"    # datetime type (format: YYYY-MM-DDTHH:MM:SS)
```

## General Behavior

Arguments are always uppercased and prefixed with `JANUS_ARG_`.  They can be interpolated into the script using the double curly brace syntax.

All arguments are also present in the environment as well, so you can use them in the script like you would any other environment variable.

Assume you have a variable called `NAME`, this is how you would access it within your script.

```bash
#!/bin/bash
echo "Hello, $JANUS_ARG_NAME!"
echo "Hello, {{JANUS_ARG_NAME}}!"
```

## Default Values

Arguments can have default values.  If the argument is not provided by the user, or is left empty, the default value will be
used.  When starting the job from the UI the default value will be pre-filled if one was provided when creating the job.

An argument without a default value has to be given a value every time the job is run.

## Allowed Values

Arguments can have allowed values.  If the user provides a value that is not in the allowed list, the job will not start.
When using allowed values the default value must be one of the allowed values.

## Validation

Every value is checked by the Janus server before a run starts, whether it came from the run form or the
[REST API](../api.md).  A run with a value that does not pass is refused with a message naming the argument, and nothing is
executed.

| Argument                  | Accepted values                                                        |
|---------------------------|------------------------------------------------------------------------|
| Has allowed values        | Exactly one of the allowed values (the input type is not checked)      |
| `string`                  | Any text                                                               |
| `number`                  | A number such as `42`, `-3.5` or `1e6`                                 |
| `date`                    | A date in the form `YYYY-MM-DD`                                        |
| `datetime`                | A date and time in the form `YYYY-MM-DDTHH:MM` or `YYYY-MM-DDTHH:MM:SS` |

The default value of an argument is checked the same way when the job is saved, so a schedule or webhook never starts a job
with a default that a person could not have entered.

Validation limits a value to what the job's author allowed.  It does not make a `string` argument safe to use as code:
prefer `"$JANUS_ARG_NAME"` in quotes over the `{{JANUS_ARG_NAME}}` form, which pastes the value into the script as text.

## Sensitive

When checking the "Sensitive" box, the argument will be hidden from the logs and the UI when viewing history.

This is a great use case for passwords and API keys.

## Special Cases

### Scheduled Jobs
Scheduled jobs cannot have arguments without default values as there is no human to provide the value at runtime.

### Webhooks
Webhooks act in the same manner - all arguments must have default values. However, webhooks can pass data via POST request body which becomes available as `$JANUS_ARG_WEBHOOK_PAYLOAD`. See the [Webhooks documentation](webhooks.md) for more details.

### Input Type Considerations
- **Date/DateTime arguments**: Always passed to scripts in ISO 8601 format
- **Number arguments**: Validated by the server but passed as strings to maintain compatibility
- **Dropdown with allowed values**: Works with any input type