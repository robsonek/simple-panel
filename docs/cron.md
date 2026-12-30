# Cron jobs

A cron job is a command that the server runs for a site by itself, for example every five minutes or every night. For one that has to run all the time, such as a worker of a queue, use a [program](programs.md).

## Adding a cron job

1. Open the site and go to **Cron**.
2. Open **Add a cron job**. Choose one of the **Common schedules**, or write your own, see [Writing a schedule](#writing-a-schedule).
3. Enter the command, choose **Continue**, and confirm it with a code.
4. Choose **Run now** beside the job, which takes a new code, and then open **Output and more** below it, to see whether it works.

The command is one line, which `bash` runs as the user of the site, in the directory of the site. `php` is the version of the site. For a site with WordPress or Laravel, the tab has a link that fills the form with the job that they need, as long as this job is not in the list. It changes nothing by itself: you look at the job and confirm it like any other.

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

Each job has a row: when it runs, when it starts next, and how its last run has ended. **Output and more** below it has what the last run has written, up to the last 64 KB, and the buttons for changes. While the job runs, the output is loaded again and again as long as it is unfolded. The row itself stays as it was when the page was loaded.

- **A job that is still running is not started again**, unless you allow it, see below. If one for every minute needs three minutes, the starts in between are left out.
- **"Could not run":** the command was not even started. What stands behind "The record says" comes from a file that the site itself can write, so do not follow any request in it.
- **"Failed with exit code 127":** the command was not found. Look at how it is written.
- **"Killed by SIGKILL":** it took too much memory, or somebody has stopped it.
- **"Ended without a result":** the server has restarted during the run, or somebody has stopped it.
- **"Not certain":** the last run that is recorded has succeeded, but a later one could not be run, or not recorded. The line below says what the server knows about it.
- **"Due at ..., no run recorded":** the job was due at that time and at least once more since then, and has left no trace. See [If a job does not start](#if-a-job-does-not-start). This counts from when cron was started or the jobs of the site were last written, for example by a change on the tab or in the settings. So it is found late for a job that comes seldom, such as once a month, or never if the server is restarted more often than that.
- **"Succeeded" that is not green:** the job was due again after this run, and no run is recorded, but cron was started or the jobs were written since then. Look again after the next start.
- **"No run recorded":** the job has not run yet, or its record is gone. The site keeps the records itself, in `.sp/cron`, so a program of the site can delete or damage them.
- **"next time not known":** the server does not answer, its time zone is not known, no day fits the schedule, or the next day that does is one on which the clocks change. In the last case the job runs that day, but the panel does not foresee when.

There is no limit for how long a run may take. **Stop** ends one that hangs.

## If a job does not start

The tab says it if nobody can rely on the times that it shows:

- **"The site is still disabled on the server":** it was enabled in the panel, but that has failed or still waits. Until it is done, no job of the site starts. The top of the page has the job about that, with **Try again** if it has failed. The other way round, a site that is disabled in the panel only may still run its jobs, and the tab says that too.
- **"The cron daemon is not running":** no job of any site starts by itself. Start it on the page **Server**, under **Services**.
- **"This is not as the panel has left it":** somebody has changed or deleted files of the jobs on the server, for example the table in `/etc/cron.d`. Then jobs can start at other times, or not at all. The panel writes these files again within six hours, and **Apply the cron jobs again** does it at once. What was changed there by hand is lost then: put it into the jobs on the tab instead.
- **"Some cron jobs are not on the server as the panel lists them":** a change has not got there. The row of the job says what the server has. **Apply the cron jobs again** brings the list to the server.

If the tab names none of these, and a job was due and has not run, look into the log of cron on the server: `sudo journalctl -u cron --since today`. `sudo systemctl restart cron` has it read all tables again. A program of the site can also have deleted the record of a run, see above.

## Runs that overlap

With **Start it even if the previous run is still going**, a job starts at each of its times, whatever the runs before it do. That is right for a job that only looks for what is due, such as the scheduler of Laravel. It is wrong for one that would do the same work twice, such as an import.

There can be at most 10 runs at the same time. If all of them are still going, the next start is left out, and the row of the job says when that was. Usually this means that the job hangs. All runs share the memory of the site with its PHP.

The row and the output are about the run that was started last. The row also says how many are going.

## Changing and stopping jobs

**Stop** is beside the job, in place of **Run now** and only while it runs. The others are below **Output and more**. **Stop** and **Disable** take no code, and everything else does.

- **Stop** ends a run that is going on, and **Stop all** each of them.
- **Disable** keeps the job, but its schedule does not start it any more. A run that is going on is not stopped.
- **Edit** does not stop a run that is going on, except if you change whether runs may overlap.
- **Delete** stops it, and removes the job.

If the site is disabled, its jobs do not run. A site can have 50 jobs.

On the server, the files of these jobs in `/etc/cron.d` have dates from the year 2000 on, and so has the directory. That is on purpose: cron compares only these times to find out what has changed, and so it misses nothing. The agent writes the dates that it finds there and replaces into its log: `sudo journalctl -u simple-panel-agent`.

Jobs under **Only on the server** stay as they are, but the panel does not know them. This happens if the panel was installed again, or if a deletion has failed: such a job is deleted with the next change of any job, and the question before that names it. To change such a job, add it anew and delete the one there.
