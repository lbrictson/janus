# Scheduling

Janus allows jobs to be scheduled to run on a fixed schedule.  Schedules are always defined in cron syntax.

Read more about cron syntax [here](https://crontab.guru/).

## Creating a Schedule

When editing or creating a job set a valid cron expression in the "Cron Schedule" field and flip the "Schedule Enabled" slider to the on position.

Jobs will fail to save if the schedule is invalid.

## Time Zone

A schedule's hours are read in a time zone.  `0 6 * * *` means 6:00 AM in that zone, and it keeps meaning 6:00 AM there when
the clocks change for daylight saving time.

Each job has a **Time zone** field under its cron schedule:

- Leave it empty to use the time zone of the Janus server.  The field shows which zone that is.  In a container this is
  usually UTC unless the `TZ` environment variable is set.
- Enter an IANA time zone name such as `America/Chicago`, `Europe/London` or `Asia/Tokyo` to have the schedule follow that
  zone whatever the server is set to.  The field suggests names as you type.

Jobs will fail to save if the time zone is not a known name.  The time zone a job uses is shown next to its schedule on the
project page, the job page and the Scheduled jobs page.

Janus carries its own copy of the time zone database, so named zones work in the `slim` container too.

On the day the clocks go forward, a schedule set for a time inside the skipped hour does not run that day.

## Editing Behavior

The following cases have these outcomes:

- Job has schedule enabled and you change it to not:  The job will no longer run on the schedule.
- Job has schedule disabled and you enable it:  The job will run on the schedule.
- Job has schedule enabled and you change the schedule:  The job will run on the new schedule.