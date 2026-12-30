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

## A disk that fills

The panel looks at the disks every ten minutes and warns before one is full: "The disk with / will be full in about 5 hours". It does that if a disk has grown again and again, and at this pace would be full soon:

| It has grown for | Full within |
|---|---|
| an hour and a half | 2 hours |
| 8 to 10 hours | a day |
| 4 to 5 days | 2 weeks |

An upload or a new version of a site is over before that, and is no warning. A nightly backup that is deleted again is none from the second night on; a large one that comes only once a week can bring a warning each time. For the last line, the panel counts with the room that was left at the fullest moment of the last day, because that is when the disk will be full first. The warning then says how much that was.

It cannot see everything coming. Only the warning about a full disk comes, from 85 % on, if:

- a site fills the disk within an hour or two, or in a few large steps. Steps that are more than three hours apart only count after four days,
- the disk is filled at an hour at which a backup had filled it as much the day before,
- something grows only on one day of a week, such as a weekly backup that stays. What grows only on working days can be told late, and the warning can go away over the weekend.

What to do:

1. Look at the site that is named: a log that nobody empties, a cache, or files that visitors upload. The warning only names one once it is certain how much it grew, which usually takes some hours. Until then, the page **Disk space** shows what is large.
2. Delete what is not needed, or get a larger disk. The page **Disk space** says how to make room. If there is enough again, the warning goes away within ten minutes. Otherwise it goes once the disk has not grown for a while: after 40 minutes, 4 hours or two days, for the three lines above.
3. If nobody knows why a site grows, [disable it](sites.md#turning-a-site-off): somebody may have broken into it.
4. If the disk is full already, go to [The disk is full](backups.md#the-disk-is-full).

A site can keep files from being counted, for example in a directory that it has closed. The warning names such sites as not counted as a whole.

## What takes space on the disk

The page **Disk space** lists the sites with what each takes, the largest first, and below them the backups on this server, MariaDB itself and everything else. From the eleventh site on they are in one line that unfolds. It says how much they take together, and has an orange dot if one of these numbers is old or not complete, or if some of them have none. A disk that is nearer to its largest number of files than to its size shows these numbers first, and those with the most files. If a disk is full or fills, the top of the page says how much of what is used the list does not explain, who has grown as far as that is known, and what makes room at once. If nothing that is counted has grown, look at **Everything else**: the commands below find what is in it. **Dashboard**, **Server** and **Sites** lead there. The tab **Overview** of a site shows it for that site.

- **Files:** everything in the directory of the site, with sessions and temporary files of PHP. Temporary files that its services have elsewhere are named apart.
- **Databases:** the files of MariaDB. They stay as large as they were when rows are deleted, so the tab **Databases** can show less.
- **Logs:** those of the web server and of PHP.
- **At least:** something could not be counted, for example because the site has closed a directory, it was too much to look at all of it, or the last count has failed. The page says what is missing. What was not counted yet, or is not known, has a line of its own without a number. If you have mounted a disk of its own at the directory of a site, its files are not counted on this page, and the page says so.
- **Everything else:** what the disk says is used, without all of the above. That is the system with its programs, logs and temporary files, and what a restore is working on. If something above is not certain, it is "at most" so much. The disk is asked right now and the sites were counted some hours ago, so this is no exact number. If it is large, look on the server.

This shows the largest directories of a site, if you are logged in over SSH as its user. `cat -v` at the end writes odd characters in names as letters, so that no name can do anything to your terminal:

```sh
du -h --max-depth=3 . | sort -h | tail -n 20 | cat -v
```

And this the largest ones of the whole server:

```sh
sudo du -xh --max-depth=3 / | sort -h | tail -n 20 | cat -v
```

If even that does not show where the space is, a program writes to a file that was deleted. A restart of this program, or of the server, frees it.

The sites are counted every six hours, and earlier once a disk has changed a lot, or will be full within a day. The count works slowly on purpose, so that visitors do not notice it: for all sites together at most one twentieth of the time, and at most one tenth in these two cases. Only the first count of a site comes at once. With many sites that have hundreds of thousands of files each, a number can therefore be days or even weeks old. The page shows when each one was counted, and says so if it was more than a week ago. A new site is counted within some minutes, or as soon as the count of another one is through. The backups on this server are counted beside the sites, for half an hour at most. During a backup, a restore or a deletion of a site, the count of this site waits. On a disk with XFS or Btrfs, copies of a file can share their space, and each of them counts as a whole here.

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

## Recommendations

Some settings of the server are not those of the panel, but the sites depend on them. If one is wrong, the page **Server** says so under **Recommendations**. Each line unfolds, with what it leads to and one command that corrects it. The panel does not change these settings by itself. Only [the one about open sites](#sites-that-reach-everything) is followed in the panel and has no command.

1. Choose **Copy the command**.
2. Log in to the server over SSH as its administrator, paste the command and press Enter. It says what it does, and at its end what has changed.
3. Load the page again. The recommendation is gone once the setting is right.

You can run each command again at any time. If something fails, or if you press Ctrl-C, it takes back what it has done and says why. Only a program for the clock stays on once it is.

A wrong clock is also a warning on the dashboard, because nobody can sign in once it is too far off. In the first minutes after a start of the server, nobody knows yet whether something sets it.

**Hide** puts a recommendation that you do not want to follow below the others, and **Show again** brings it back. It also comes back by itself once the panel would recommend something else, for example because MariaDB needs twice as much by then, or if the same goes wrong again after it was right.

What the panel cannot find out, for example because MariaDB does not run, is named at the top of the page. It does not count as in order.

### Sites that reach everything

"3 sites reach everything on this server" names the sites whose [network is open](sites.md#what-a-site-reaches). They also reach everything in its private network. Whoever breaks into one of them gets to your other applications and servers from there. This is a recommendation and no warning: nothing is broken, and nobody gets a mail about it.

1. Choose the first site, which leads to its tab **Network**, and then **Close the network**. The tab and the question say what stops working.
2. Try the site. If something is refused, [allow just that](sites.md#if-something-is-refused).
3. Go on with the next one, as soon as you know that the first one works.

If you hide it, it stays hidden, also for further sites, until no site is open any more. It is not there while the rules below cannot be loaded, because no site can be closed then.

### The rules for the network

The panel notes in a table of nftables what the sites on this server reach. On a server whose system knows no such rules, for example some containers, that is not possible, and there is nothing to correct: hide it. All sites run as usual there, but [no network of a site can be closed](sites.md#what-a-site-reaches): a new site is open there, and takes a code. On any other server, the panel tries to load them again every few minutes.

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

During an update of the panel, its pages are away for some seconds. The websites go on. If a new version changes the settings of PHP, as 0.5 did, PHP reads them again: requests that it is answering have up to 10 seconds to end, and new ones wait for that long.

The server looks for updates every 6 hours, and before an installation. Under **Updates**, the page **Server** shows what waits, and **Install** installs that at once. Your own changes to configuration files stay, and nothing is ever removed. Services that use a replaced file are restarted by themselves shortly afterwards: nginx is away for a moment, which cuts off downloads, and PHP lets requests that it is answering end for up to 10 seconds. If a service cannot be restarted, its line under **Services** says why, and the server tries it again. How an installation went is on the page **Jobs**.

A package that is held back is not installed: somebody holds it with `apt-mark hold`, or others would have to be removed for it. The page names it.

If you want to choose the moment, for example because an update of MariaDB stops the databases for some seconds, unfold **Automatic updates** and choose **Turn off** beside the source from which the update comes, here MariaDB. Security updates from there wait then as well, until you install them on this page. Those of Debian itself cannot be turned off in the panel.

If you have added a repository of your own, for example that of Docker, the panel does not have its packages updated by themselves. Once something from there is pending, the page lists it as "Other repositories", and **Install** installs it.

If an installation was cut off, the page offers **Finish the installation** at its top.

### Going back to an earlier version

**Do not install an earlier version over a later one.** The panel does not start with a database that a later version has changed, and no command puts one from before in its place. The websites go on. That is so from 0.6 to 0.5, and from 0.5 to 0.4. If you go back to 0.4, this is so as well:

- A site whose network is closed stays closed, also after a restart of the server. But nothing allows it anything more, and if something else removes the rules, nothing brings them back before the next restart, and the site is open until then.
- Backups that 0.5 or a later version has made of a site with a closed network cannot be restored. Those of other sites can, but as long as the network of any site on the server is closed, that of a site that you bring back is closed as well, until the later version is there again.
- If you have set [weeks or months](backups.md#keeping-backups-for-longer) for backups, no old backup is deleted, and the disk fills in the end.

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

After an update, the panel writes its files on the server again, but never one that somebody has changed by hand. Such files are listed under **Files of the panel** on the page **Server**. **Write again** replaces one with that of the panel, and the change is lost. Those of a site are on the tab **Overview** of the site.

See [Settings of your own](own-settings.md) for changes that stay.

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
