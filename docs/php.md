# PHP

Several versions of PHP can be installed next to each other, and each site uses one of them.

## Changing the version of a site

1. Open the page **PHP**. If the version is under **Available**, choose **Install** beside it. It begins without the extensions that you have added to another version, so add them now, see [Extensions](#extensions).
2. Open the site and go to **Settings**. Choose the version under **PHP version**, and then **Save and apply**. The next page says that PHP of the site restarts, and needs no code.
3. Look at the site. If it does not work, choose the previous version again.

The page **PHP** and the tab **PHP** of a site say until when PHP itself supports a version, as [php.net](https://www.php.net/supported-versions.php) does. After that it is at its **End of life**. Take the newest version that your application supports. The panel warns about a site whose version is at its end of life.

The packages of such a version can still be new: their maintainer, [packages.sury.org](https://packages.sury.org/php/), carries security fixes over to them from newer versions, but promises nothing. The page **PHP** says from which day the package of each version is, if that is known. That is the day on which it was built, and a new day does not have to mean a new fix. So take a newer version as soon as your site allows it, and do not hurry because of the date alone.

Cron jobs, programs and SSH sessions use the version of the site, too.

**Remove** takes a version off the server. The button is only there if no site uses the version. Beside a version, "End of life" and a day says that PHP itself no longer supports it, and **Support ends soon** that it does so for less than three months. Versions at their end of life that nobody uses are folded at the end of **Available**.

What has to be done is at the top of the page: **Repair** if packages of a version are missing or half installed, and **Install** if a site is set to a version that the server does not have, for example because somebody has removed it there. PHP of such a site cannot start without it.

## Limits of a site

The tab **PHP** of a site has these limits:

| Limit | New site | Possible | What it means |
|---|---|---|---|
| **Memory limit (MB)** | 256 | 64 to 4096 | The most memory that one request may use. |
| **Largest upload (MB)** | 64 | 1 to 2048 | The largest file that a visitor can upload. |
| **Execution time (seconds)** | 60 | 10 to 3600 | How long a script may run before PHP stops it. |
| **Input variables** | 3000 | 1000 to 100000 | The most form fields that PHP reads from one request. |
| **Processes** | 5 | 1 to 200 | How many requests PHP handles at the same time, while others wait. |

- **"Allowed memory size exhausted" in the log:** raise **Memory limit (MB)**.
- **The site is slow when many people are there:** raise **Processes**. PHP, the cron jobs, the [programs](programs.md) and the [Redis](redis.md) of a site together can have 75% of the memory of the server, and the panel warns if the processes of PHP alone can be more than that.

**On the server**, at the top of the tab, says whether this is what counts. If several things are so at once, the worst comes first:

- **Settings in force:** PHP of the site runs with what is saved.
- **Settings not in force yet:** the job that brings a change to the server has not ended. If the server still has other values until then, the tab names them.
- **Other settings in force:** the server has another version or other limits, and the tab names them. This happens after a restore on the server, for example. The overview of the site applies the settings of the panel again.
- **Does not run:** the site shows only errors. The page **Server** can start its PHP.
- **Not certain:** the last job has failed, somebody has changed something of the site on the server, or the site needs you. The overview says what.

After a change of the limits, requests that PHP is answering have up to 10 seconds to end, and new ones wait for that long. What takes longer is cut off, so change limits at a quiet time.

## Extensions

Each version has what WordPress and Laravel need. On the page **PHP**, the line below a version says how many extensions it has, and which of them were added. It unfolds: first what is installed, with what comes with each version, and then what can be added, with what each of them is for. Choose **Add** beside it. All sites with this version get it, also in their cron jobs, programs and SSH sessions, and their PHP is restarted for that. What PHP always has, such as JSON, OpenSSL and PDO, is not in the list. A version that is installed later begins without what you have added to another one.

Think twice about imagick if a site accepts uploads: it reads hundreds of formats, and security holes are found in it again and again. It is worse if Ghostscript is on the server, because ImageMagick runs it for PDF files. The line has an orange dot if a version has imagick and the server has Ghostscript, or if it is not known whether it has.

If the page says that not all sites use the extensions of their version yet, restart the PHP of those that it names, on the page **Server** under **Services**.

Others can only be installed on the server. This lists all that there are for PHP 8.5:

```sh
apt-cache search --names-only '^php8.5-'
```

And this installs YAML for it:

```sh
sudo apt install php8.5-yaml
```

Then restart the PHP of the sites that need it, on the page **Server** under **Services**. Such an extension is updated together with PHP.

## Mails

The panel has no mail server. Have each site send its mails over SMTP, with the mail server of your mail provider: WordPress needs a plugin for that, and Laravel the settings `MAIL_...` in its file `.env`.

The function `mail()` of PHP, which many applications use if nothing else is set, needs a program on the server. In a site it fails at once if there is none, or if you have installed Postfix or another mail server that takes mails only from programs with more rights than a site can have. The [log of PHP](logs.md) then has "mail() has sent nothing" with the reason, also if a cron job, a [program](programs.md) or an SSH session has called it. A program that sends over SMTP by itself, such as `msmtp-mta`, works.

- **`mail()` has kept processes of PHP busy before the update to version 0.5:** restart the PHP of the site once, on the page **Server** under **Services**. That ends what still waits there. A program of the site that runs already needs a restart too. For a cron job that still runs, choose **Stop**: it would wait without end, and its next starts are left out meanwhile. An SSH session waits until somebody closes it.
- **An application starts `/usr/sbin/sendmail` itself,** such as Laravel with `MAIL_MAILER=sendmail`: it can wait for Postfix without end. Use SMTP there as well.
- **`mail()` still waits for Postfix, although you have set no `sendmail_path`:** below a line with a backslash, a `$` or a text that goes on in the next line, the panel takes each mention of `sendmail_path` in the same file for a choice of yours, even the comment `;sendmail_path =` that `php.ini` comes with, and leaves `mail()` as it was. Move such a line of yours from `php.ini` into a file of its own in the directory `conf.d` beside it, such as `98-own.ini`, both below `/etc/php/VERSION/fpm` and `/etc/php/VERSION/cli`.
- **A static site or a reverse proxy has no PHP of its own.** If one of its cron jobs or SSH sessions runs `php` nevertheless, `mail()` can wait for Postfix without end there.

To have `mail()` start another program for all sites with this version of PHP, set `sendmail_path` yourself, for example in these two files for PHP 8.4. The first one is for websites, the second one for cron jobs, programs and SSH:

```sh
echo 'sendmail_path = "/usr/bin/msmtp -t"' | sudo tee /etc/php/8.4/fpm/conf.d/99-mail.ini /etc/php/8.4/cli/conf.d/99-mail.ini
```

The panel leaves these files alone and takes them up within six hours. Until then, the page of a site can say that files of it are still those of an earlier version. For a site that needs it now, choose **Apply the settings again** there.

- **On the command line, one version decides for all,** because a site can start other versions of PHP there than its own. As soon as one has another program in `/etc/php/VERSION/cli`, or in `cgi` or `phpdbg` beside it if you have installed that, the panel leaves `mail()` on the command line alone for all versions. Where nothing is set, it then waits for Postfix without end. So write the second file for each version.
- **Other options than `-t` and `-i` behind `/usr/sbin/sendmail` count as another program too,** and with Postfix it waits without end.
- **A file that you give to PHP with `-c` or `PHPRC` does not decide:** a `sendmail_path` in it does not count. Write `php -d sendmail_path="..."` in its place.
- **A PHP that is not from the packages,** such as one in `/usr/local`, needs the same `-d`, because the panel does not know its settings.

## If PHP cannot be updated

PHP comes from [packages.sury.org](https://packages.sury.org/php/). If that cannot be reached, the page **Server** says so, and what is installed goes on working. Wait for some days first. If it ever stops for good, see [PHP without Sury](php-without-sury.md).
