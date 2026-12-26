# Logs

The tab **Logs** of a site shows what has happened in it. Look there first when a page shows an error.

## Finding the reason of an error

1. Open the site and go to **Logs**.
2. Choose **PHP** under **Log**. A page that is empty or says 500 usually has its reason there.
3. Open the page that does not work once more in another window. The log is loaded again every 5 seconds, and the newest line is the last one.

If there is nothing, look at **Errors of nginx**, and at the log of the application itself. Laravel has one in `storage/logs` of the project.

## The logs of a site

- **Requests:** each page and file that somebody has asked for, with his address and the status of the answer. 200 is a success, 404 was not found, and 500 and more are errors.
- **Errors of nginx:** what the web server could not do.
- **PHP:** errors and warnings of PHP.
- **Cron jobs, last run:** what the last run of each cron job has written.

What a [program that runs all the time](programs.md#the-output) writes is on its own page, which the tab **Programs** leads to.

**Only lines with this text** shows the lines with an address or a path, for example. Upper and lower case differ.

## Older logs

The server keeps 14 older files of each log, one for each day or 100 MB. Read them over [SSH or SFTP](ssh.md) as the user of the site, in the directory that the tab names. The older ones are compressed:

```sh
ls /var/log/simple-panel/sites/example.com
zcat /var/log/simple-panel/sites/example.com/access.log.2.gz | tail
```

Logs are not in the backups.
