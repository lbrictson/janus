# AWS SNS

Janus is capable of sending notifications to AWS SNS topics.  This allows you to trigger AWS services based on Janus job events or receive
notifications via email, sms and other channels.

Create a new AWS SNS channel at `/notifications`

## Configuration

| Config Item       | Explanation                       |
|-------------------|-----------------------------------|
| Topic ARN         | ARN of the SNS topic              |
| AWS Region        | AWS Region for this SNS topic     |
| Access Key ID     | AWS Access key ID                 |
| Secret Access Key | AWS Secret access key             |

## Permissions

The AWS Access Key ID and Secret Access Key should be for an IAM user with the following permissions:

```json
{
    "Version": "2012-10-17",
    "Statement": [
        {
            "Effect": "Allow",
            "Action": [
                "sns:Publish"
            ],
            "Resource": "$yourArnGoesHere"
        }
    ]
}
```

## Message

The message is JSON:

```json
{
  "job_name": "nightly-backup",
  "job_id": 12,
  "project_name": "ops",
  "run_id": 871,
  "job_status": "Failure",
  "job_duration": "2.41s",
  "callback_url": "https://janus.example.com/projects/3/jobs/12/run/871",
  "trigger": "Scheduler",
  "triggered_by": "SYSTEM",
  "exit_code": 1,
  "output_tail": "copying files\ndisk full\n\nError: command failed: exit status 3",
  "event_source_name": "janus"
}
```

`job_status` is `Starting`, `Success`, `Failure` or `Cancelled`.  `output_tail` is only present when the run failed or was
cancelled, and `cancelled_by` only when a person cancelled it.  See
[what a notification says](../understanding-jobs/notifications.md#what-a-notification-says).

## Notes

The topic must already exist, Janus does not attempt to create the topic if it is missing.