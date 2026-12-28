# Cron jobs

A cron job is a command that the server runs for a site by itself, for example every five minutes or every night. For one that has to run all the time, such as a worker of a queue, use a [program](programs.md).

## Adding a cron job

1. Open the site and go to **Cron**.
2. Choose one of the **Common schedules**, or write your own, see [Writing a schedule](#writing-a-schedule).
3. Enter the command, choose **Continue**, and confirm it with a code.
4. Choose **Run now** beside the job, and then **Output**, to see whether it works.

The command is one line, which `bash` runs as the user of the site, in the directory of the site. `php` is the version of the site. For a site with WordPress or Laravel, the tab has a link that fills the form with the job that they need. It changes nothing by itself: you look at the job and confirm it like any other.

Do not write passwords into a command. All administrators see it, and it is kept in the logs of the panel. They belong into a file of the site, outside of the public directory.

## Writing a schedule

A schedule has five fields: minute, hour, day of month, month and day of week. `*` stands for every one.

| Schedule | When it runs |
|---|---|
| `*/10 * * * *` | every 10 minutes |
| `30 2 * * *` | every day at 02:30 |
| `0 8 * * 1` | every Monday at 08:00 |
| `0 6-18 * * *` | every hour from 06:00 to 18:00 |
| `0 0 1 * *` | on the first day of every month |

The times are in the time zone of the server, which the tab names.

## What happened

The list shows how the last run has ended and when the next one is. **Output** has what the last run has written, up to the last 64 KB.

- **A job that is still running is not started again**, unless you allow it, see below. If one for every minute needs three minutes, the starts in between are left out.
- **"Failed with exit code 127":** the command was not found. Look at how it is written.
- **"Killed by SIGKILL":** it took too much memory, or somebody has stopped it.

## Runs that overlap

With **Start it even if the previous run is still going**, a job starts at each of its times, whatever the runs before it do. That is right for a job that only looks for what is due, such as the scheduler of Laravel. It is wrong for one that would do the same work twice, such as an import.

There can be at most 10 runs at the same time. If all of them are still going, the next start is left out, and the list says when that was under **Skipped start**. Usually this means that the job hangs. All runs share the memory of the site with its PHP.

The list and **Output** show the run that was started last, and how many others are still running.

## Changing and stopping jobs

- **Stop** ends a run that is going on, and **Stop all** each of them. It is only there while the job runs.
- **Disable** keeps the job, but its schedule does not start it any more.
- **Edit** does not stop a run that is going on, except if you change whether runs may overlap.
- **Delete** stops it, and removes the job.

If the site is disabled, its jobs do not run. A site can have 50 jobs.

On the server, the files of these jobs in `/etc/cron.d` have dates from the year 2000 on, and so has the directory. That is on purpose: cron compares only these times to find out what has changed, and so it misses nothing. The agent writes the dates that it finds there and replaces into its log: `sudo journalctl -u simple-panel-agent`.

Jobs under **Only on the server** go on running, but the panel does not know them. This happens if the panel was installed again. To change such a job, add it anew and delete the one there.
