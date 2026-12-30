# Server and updates

The server looks after itself for the most part. What needs you is on the **Dashboard**, with a link to the place where you solve it.

## The dashboard

Look at the top of the **Dashboard** first:

- **What is dangerous is red,** the worst first, with the button that solves it or the page on which you do. If the same is wrong with several sites, that is one bar with their names, and each name leads to its place.
- **What keeps visitors or you out,** without any danger to the server, is orange below that, such as a rule of the firewall that closes the port of your websites. A port that you have opened for some networks only, or closed for HTTP/3, just has a dot at **Firewall** there.
- **What could not be checked,** and why, is one line below that. Nothing is well only because the panel could not look at it.
- **Can wait** has one row for each thing that is not dangerous. The line with the arrow says more about it.
- **All is well,** says a green line if there is nothing of all that. "Everything that the panel checks is in order" is only said if all of it was looked at. "Nothing needs you right now" means that there is something besides that needs nobody: a [recommendation](#recommendations), a site that is turned off or being changed, or a firewall that lets only you reach SSH. A cron job that has failed is never on the dashboard: the pages of its site say it.

Something goes away once it is solved. Below that are the number of the recommendations, your sites by how they are, the load, the memory and the disks of the server, updates, the firewall, the last backup and the last jobs. An orange or red dot is before what one of the warnings is about. "Without a problem of their own" are sites that would be well, but for something that is wrong with the whole server.

Look at it once a week, for example, and have the server [send you a mail](notifications.md) when something is new there. `sudo simple-panel status` says the same on the server, and a monitoring system can run it for you, see [Status on the command line](status.md).

## The page of the server

The page **Server** is short as long as all is well. What does not work is in red at its top, with the button that solves it, or with what to do. What can wait has an orange dot in the section that it is about. A line with an arrow unfolds, and says itself if something in it is not as usual: "Automatic updates: on, but not for MariaDB". What the panel could not find out just now is named at the top, so nothing is well only because it is missing. "Up to date" and "on for everything listed here" are only there if all of that is known.

## A disk that is almost full

From 90 % on, the panel warns, and from 95 % on in red. That goes for the number of files as well, if the disk has a limit for it. The warning names the site that has grown the most within the last week, if one has grown much.

1. Look at that site first: a log that nobody empties, a cache, or files that visitors upload. The page **Disk space** shows what takes the most, and says how to make room.
2. Delete what is not needed, or get a larger disk. The warning goes away as soon as there is enough room.
3. If nobody knows why a site grows, [disable it](sites.md#turning-a-site-off): somebody may have broken into it.
4. If the disk is full already, go to [The disk is full](backups.md#the-disk-is-full).

## What takes space on the disk

The page **Disk space** says how full each disk is right now, and lists the sites with what each takes, the largest first. Below them are MariaDB itself, the backups on this server and everything else. **Dashboard**, **Server** and **Sites** lead there. The tab **Overview** of a site shows it for that site.

Each time that you open or reload one of these pages, the sizes are measured anew, but not again within a minute. Until that is done, the last number stays there, and the new one takes its place by itself. The page says when everything was counted, and at a number only if that was earlier. That takes some seconds, and with hundreds of thousands of files some minutes, because the panel works slowly on purpose, so that visitors do not notice it. Once a night everything is measured without you. So a number also says how much it has changed: "+1.2 GB in 7 days".

- **Files:** everything in the directory of the site, with sessions and temporary files of PHP.
- **Databases:** the files of MariaDB. They stay as large as they were when rows are deleted, so the tab **Databases** can show less.
- **Logs:** those of the web server and of PHP.
- **At least:** something could not be counted, for example because the site has closed a directory, or because it took more than ten minutes.
- **Everything else:** what the disk says is used, without all of the above. That is the system with its programs, logs and temporary files, and what a restore is working on. If it is large, look on the server.

This shows the largest directories of a site, if you are logged in over SSH as its user. `cat -v` at the end writes odd characters in names as letters, so that no name can do anything to your terminal:

```sh
du -h --max-depth=3 . | sort -h | tail -n 20 | cat -v
```

And this the largest ones of the whole server:

```sh
sudo du -xh --max-depth=3 / | sort -h | tail -n 20 | cat -v
```

If even that does not show where the space is, a program writes to a file that was deleted. A restart of this program, or of the server, frees it.

## Jobs

Every change of the server runs as a job. After you have saved something, the page of its job shows the progress and the result. You can leave this page: the job goes on. The page **Jobs** lists the last 50.

- **Failed:** the message says why. Most changes are taken back then, and you can try again once the reason is gone.
- **Interrupted:** the panel was restarted or has lost contact with its agent during the job. The change may be complete, partial or missing, so look at the result before you start the job again.
- **Queued:** the job has not begun. Another one has to end first, and the page says which and why, or the panel cannot reach its agent, the service that makes the changes: `sudo systemctl status simple-panel-agent` on the server says how that is.

Nobody can stop a job in the panel, also not one that waits. Without JavaScript, reload the page to see how it goes on.

## Restarting services

The page **Server** lists the web server, the database, the PHP of each site and others under **Services**. The PHP of all sites where it runs as usual is in one line, which unfolds.

**Restart** first says what it interrupts, and begins once you confirm that. It then tests whether the service can start again with its present files, and otherwise leaves it running; only for cron there is no such test. For a service that does not run, the button is **Start**. That interrupts nothing, so it begins at once. If the service has come back by itself before the job begins, it is restarted.

A restart of nginx interrupts all sites and the panel for a moment, and cuts off downloads that are running. One of PHP lets the requests of this site that it is answering end for up to 10 seconds, and new ones wait for that long. For a new version of a project it is not necessary: the site has [a command of its own](deployment.md#why-the-reload-comes-last) for that. A restart of MariaDB takes the databases away for some seconds. It does not wait for the programs of the sites, so a job that is at work has to cope with that.

The [Redis](redis.md) and the [programs](programs.md) of a site are on their tabs of the site, and not in the list. SSH and the firewall are not there either, because a mistake with them would lock you out.

## Restarting the server

Some updates only take effect after a restart of the server. The dashboard says when that is so. Open the page **Server**, choose **Restart the server** and enter a code. For a minute or two, neither the sites nor the panel can be reached.

If a site has [programs](programs.md) that are at work, it can take up to ten minutes longer: they may finish their job first, and until then their databases and Redis stay. Do not cut the power meanwhile. Many providers do just that if you restart the server on their page.

## The rules for the network

A table of nftables keeps every site from the rest of this server and from private networks, see [What a site reaches](sites.md#what-a-site-reaches). It is loaded when the server starts, before any site, and the panel brings it back within seconds if something removes it.

If it cannot be loaded, the dashboard says so with a command that shows why. The panel tries it again every few minutes. Until that is repaired, no site can be created, and after a restart of the server no site starts.

## Recommendations

Some settings of the server are not those of the panel, but the sites depend on them. If one is wrong, the page **Server** says so under **Recommendations**. Each line unfolds, with what it leads to and one command that corrects it. The panel does not change these settings by itself.

1. Choose **Copy the command**.
2. Log in to the server over SSH as its administrator, paste the command and press Enter. It says what it does, and at its end what has changed.
3. Load the page again. The recommendation is gone once the setting is right.

You can run each command again at any time. If something fails, or if you press Ctrl-C, it takes back what it has done and says why. Only a program for the clock stays on once it is.

A wrong clock is also a warning on the dashboard, because nobody can sign in once it is too far off. In the first minutes after a start of the server, nobody knows yet whether something sets it.

**Hide** puts a recommendation that you do not want to follow below the others, and **Show again** brings it back. It also comes back by itself once the panel would recommend something else, for example because MariaDB needs twice as much by then, or if the same goes wrong again after it was right.

What the panel cannot find out, for example because MariaDB does not run, is named at the top of the page. It does not count as in order.

### Passwords over SSH

```sh
sudo simple-panel ssh confirm
```

As long as SSH accepts passwords, whoever can reach it can try to guess one. Log in with your key and run the command in that session: from then on, SSH accepts only keys, and root cannot log in unless root is the administrator. In a session that was opened in another way, it changes nothing and says why, so that you do not lock yourself out. If you need passwords, hide the recommendation. Nothing else warns of them, and nobody gets a mail about it.

### The clock

```sh
sudo simple-panel server clock
```

It turns on the program that sets the clock, or installs `systemd-timesyncd` if there is none. That takes up to two minutes. If the clock is still not set after that, the network of the server lets no time through: that is NTP, port 123 over UDP. Ask your provider about it.

### Swap

```sh
sudo simple-panel server swap
```

It makes the file `/swapfile` with 2 GB, which is also used after a restart of the server. If there is such a file already, it uses that. If that is not possible, or if others than root could have opened the file, it makes a new one and deletes the previous one. It needs 4 GB of free space, and the page recommends it from 6 GB on; [The disk is full](backups.md#the-disk-is-full) says how to make room.

Each site can use at most 512 MB of the swap for its PHP, cron jobs, programs and Redis together, and as much again for its SSH sessions. So one that wants too much memory cannot fill it for all others.

### The memory of MariaDB

```sh
sudo simple-panel server mariadb-memory 1152M
```

The page has the size that fits your server: the data and a quarter more, but at most a quarter of the memory. It recommends more once the data is half as much again as MariaDB can keep in the memory, and less if MariaDB may take more than 60 % of it and less than 8 GB are left for everything else.

MariaDB restarts for this, so for some seconds sites have no database: choose a quiet moment. The command tests the configuration of MariaDB before that, waits for a backup or a restore that needs it, and goes back to the previous size if MariaDB does not start with the new one.

The size is in the file `/etc/mysql/mariadb.conf.d/95-buffer-pool.cnf`. It is yours: neither the panel nor an update changes it. To go back, delete it and restart MariaDB on the page **Server**. If another file with a later name sets the size as well, the command names it and changes nothing.

### Memory for Redis

```sh
sudo simple-panel server overcommit
```

The page recommends this only if a site has [Redis](redis.md). When Redis writes its data to the disk, a second process does that, which shares the memory of the first one. Without this setting, Linux can refuse to start it although it needs hardly any memory of its own, and then the data is not written: a crash loses what came since the last time, or the files of Redis grow and grow. Nothing is interrupted.

The setting is `vm.overcommit_memory = 1` in the file `/etc/sysctl.d/95-overcommit.conf`, and counts for all programs of the server. The file is yours: neither the panel nor an update changes it. To go back, delete it and restart the server. If another file has the setting already, that one stays and no new one is made. If a file with a later name has another value, the command names it and changes nothing.

### The numbers of accounts

```sh
sudo simple-panel server user-numbers
```

Every account of a server has a number, and those from 20000 to 29999 are for sites. `useradd` gives a new account the highest number and one more, so after the first site a person gets one of these. The command sets `UID_MAX` and `GID_MAX` in `/etc/login.defs` to 19999, so new accounts get a number below again. The setup of a new server does the same. On a server that has the panel already, the setup changes nothing about it and names this command. Accounts that are there already keep their number, and nothing is interrupted. `adduser` counts from below and needs nothing.

The file is yours. The command lowers what is higher than 19999, and leaves a lower limit that you have set. If Debian asks what to do with the file when you upgrade it to its next version, keep yours, or run the command again afterwards.

If an account of a person has such a number already, the page names it. It can still do everything that it could before, and you can hide this. An account that has the very number of a site is named as well: it counts as that site. [Accounts for people](own-settings.md#accounts-for-people) says how to give it another number.

### Notifications by mail

```sh
sudo simple-panel notify setup
```

It asks for a mailbox at any mail provider and for your address, and sends a test mail. From then on, you get a mail when something needs you, see [Notifications by mail](notifications.md).

What Let's Encrypt has to say comes to another address, that of the whole server and not of one site: the page **Server** shows it under **More**, as **Mail for Let's Encrypt**.

## The time zone

The schedules of [cron jobs](cron.md) are in the time zone of the server. The page **Server** shows it under **State**. To change it, run this on the server, with a name such as `Europe/Warsaw` in place of `Area/City`:

```sh
sudo timedatectl set-timezone Area/City && sudo systemctl restart cron
```

`timedatectl list-timezones` lists all names. Without the restart, cron goes on in the previous zone. MariaDB takes the new one at its next restart.

The panel itself shows times in the time zone of your browser, except for those of cron jobs.

## Updates

Updates are installed by themselves every day, also those of the panel. You do not have to do anything.

During an update of the panel, its pages are away for some seconds. The websites go on. If a new version changes the settings of PHP, PHP reads them again: requests that it is answering have up to 10 seconds to end, and new ones wait for that long.

The server looks for updates every 6 hours, and before an installation. Under **Updates**, the page **Server** shows what waits, and **Install** installs that at once. Your own changes to configuration files stay, and nothing is ever removed. Services that use a replaced file are restarted by themselves shortly afterwards: nginx is away for a moment, which cuts off downloads, and PHP lets requests that it is answering end for up to 10 seconds. If a service cannot be restarted, its line under **Services** says why, and the server tries it again. How an installation went is on the page **Jobs**.

A package that is held back is not installed: somebody holds it with `apt-mark hold`, or others would have to be removed for it. The page names it.

If you want to choose the moment, for example because an update of MariaDB stops the databases for some seconds, unfold **Automatic updates** and choose **Turn off** beside the source from which the update comes, here MariaDB. Security updates from there wait then as well, until you install them on this page. Those of Debian itself cannot be turned off in the panel.

If you have added a repository of your own, for example that of Docker, the panel does not have its packages updated by themselves. Once something from there is pending, the page lists it as "Other repositories", and **Install** installs it.

If an installation was cut off, the page offers **Finish the installation** at its top.

### Going back to an earlier version

**Do not install an earlier version over a later one.** The panel does not start with a database that a later version has changed, and no command puts one from before in its place. The websites go on.

If it has happened, install the later version again. It goes on where it was:

```sh
sudo apt-mark unhold simple-panel
sudo apt-get update && sudo apt-get install simple-panel
```

This does not work if you have built the package yourself, because then no repository has the panel: build the later version, and install that file with `sudo apt install ./simple-panel_VERSION_amd64.deb`.

If the new version has a fault, leave it installed: the sites do not need the panel. [Report the fault](https://github.com/robsonek/simple-panel/issues), so that the next version repairs it.

### Where packages come from

| What | From |
|---|---|
| PHP | [packages.sury.org](https://packages.sury.org/php/) |
| nginx | [nginx.org](https://nginx.org) |
| MariaDB | [mariadb.org](https://mariadb.org) |
| Redis, once a site has it | [packages.redis.io](https://packages.redis.io) |
| The panel | its own repository, see [Checking what you install](installation.md#checking-what-you-install) |
| Everything else | Debian |

So a security update does not wait for a new version of the panel.

## Files of the panel

The panel looks at its files on the server when it starts and every six hours, and writes each one again that is not as it should be: after an update, and also if somebody has changed or deleted it. Each is tested first, and if nginx, PHP or fail2ban refuses it, what was there before stays and the sites go on. The page **Server** says so then, under **Files of the panel**.

Settings of your own have [files of their own](own-settings.md), which the panel never changes.

## The audit log

It says who has done what, from which address and with which result, in the panel and with the commands of the panel on the server. Open it with **Show** beside **Audit log**, at the end of the page **Server**. Entries stay for at least a year. What else root does on the server is not in it. What somebody types into the wrong field, such as a password in place of a name, never gets into it.

## If the panel does not open

The sites do not need the panel, and go on without it. Log in over SSH and try these, one after the other:

1. See whether its services run, and what they say:

   ```sh
   sudo systemctl status --no-pager simple-panel simple-panel-agent nginx
   sudo journalctl --no-pager -u simple-panel -u simple-panel-agent -n 50
   ```

2. See whether the disk is full. If it is, go to [The disk is full](backups.md#the-disk-is-full):

   ```sh
   df -h
   ```

3. Let the setup check and repair the server:

   ```sh
   sudo simple-panel setup
   ```

If only you cannot open it, see [Lost access](access.md#lost-access).

### The database of the panel

The panel keeps its accounts, its lists of sites, cron jobs, keys and open ports, the history of its jobs and the audit log in a file of its own, `/var/lib/simple-panel/panel/panel.db`. If its log says that this database cannot be used, the file is damaged, or another version of the panel has made it. The sites do not need it, and nothing of theirs is lost.

If you have just installed an earlier version, install the later one again, see [above](#going-back-to-an-earlier-version). Otherwise put the file away first:

```sh
sudo systemctl stop simple-panel.socket simple-panel.service
sudo mkdir -m 700 /root/panel-database
sudo sh -c 'mv /var/lib/simple-panel/panel/panel.db* /root/panel-database/'
```

Then there are two ways:

- **Take the file from the last backup of the panel.** Everything is as it was then. That works if the panel had the same version at that time:

  ```sh
  sudo env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel restore latest --host simple-panel --target /root/panel-backup
  sudo install -o simple-panel -g simple-panel -m 600 /root/panel-backup/panel/panel.db /var/lib/simple-panel/panel/panel.db
  sudo systemctl start simple-panel.socket simple-panel.service
  ```

- **Begin with a new one.** `sudo simple-panel setup` prints a link for the first account. The panel then takes over the sites that the server has, with their cron jobs, keys, Redis and programs. Open ports of your own under **Firewall** again. Other accounts, passkeys, the history and the audit log are gone.
