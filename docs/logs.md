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

**Only lines with this text** shows the lines with an address or a path, for example. Upper and lower case differ. Signs such as ␛ stand for control characters, and cannot be looked for.

Below the text, the page says if not all of a long log was searched, if older lines were left out, and if something could not be read. The output of a cron job belongs to the site, which can make it unreadable. "The log is empty" and "No line contains this text" are only there if nothing of that is so. Of the older files, only the newest is searched.

## Older logs

The server keeps 14 older files of each log, one for each day. A log that grows fast gets a new file sooner: after 100 MB, and that of PHP after 25 MB. Read them over [SSH or SFTP](ssh.md) as the user of the site, in the directory that the tab names. The older ones of nginx are compressed, those of PHP are not:

```sh
ls /var/log/simple-panel/sites/example.com
zcat /var/log/simple-panel/sites/example.com/access.log.2.gz | tail
tail /var/log/simple-panel/sites/example.com/php.log.2
```

PHP logs that a version before 0.3 has compressed stay for 14 days and are deleted then.

Logs are not in the backups.
