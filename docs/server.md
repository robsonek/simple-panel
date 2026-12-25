# Server and updates

The server looks after itself for the most part. What needs you is on the **Dashboard**, with a link to the place where you solve it.

## The dashboard

If something is wrong, the **Dashboard** has it at the top, and it goes away once it is solved. "Everything that the panel checks is in order" means that nothing needs you. If it says "Nothing needs you right now" instead, there are [recommendations](#recommendations) that can wait, or that somebody has hidden. Below that are the load, the memory and the disk of the server, the last backup, pending updates and the last jobs.

Look at it once a week, for example. The panel sends no messages.

## Jobs

Every change of the server runs as a job. After you have saved something, the page of its job shows the progress and the result. You can leave this page: the job goes on. The page **Jobs** lists the last ones.

- **Failed:** the message says why. Most changes are taken back then, and you can try again once the reason is gone.
- **Interrupted:** the panel was restarted meanwhile. Look at the result before you start the job again.
- **A job waits:** another one has to end first, and the page says which.

## Restarting services

The page **Server** lists the web server, the database, the PHP of each site and others under **Services**. **Restart** first tests whether the service can start again with its present files. For one that has stopped, the button is **Start**.

A restart of nginx interrupts all sites and the panel for a moment. A restart of MariaDB takes the databases away for some seconds.

SSH and the firewall are not in the list, because a mistake with them would lock you out.

## Restarting the server

Some updates only take effect after a restart of the server. The dashboard says when that is so. Open the page **Server**, choose **Restart the server** and enter a code. For a minute or two, neither the sites nor the panel can be reached.

The panel can do that only once the server has run for 15 minutes, so that there is always time to log in over SSH. On the server, `sudo systemctl reboot` works at any time.

## Recommendations

Some settings of the server are not those of the panel, but the sites depend on them. If one is wrong, the page **Server** says so under **Recommendations**, with what it leads to and the commands that correct it. The panel does not change these settings by itself.

1. Choose **Copy the commands**.
2. Log in to the server over SSH as its administrator, and paste them.
3. Load the page again. The recommendation is gone once the setting is right.

Nothing breaks if you run the commands twice. If something fails in the middle, they take back what they have done and say so, and the lines above that say why.

| Recommendation | When it is there | What the commands do |
|---|---|---|
| The clock is not synchronized | Nothing sets the clock by the time of the internet. | They turn that on. It takes up to a minute. |
| There is no swap | The server has nothing to help out when the memory is full. | They make the file `/swapfile` with 2 GB, which is also used after a restart. If there is such a file already, they use that. |
| MariaDB has too little memory for its data | There is more than half as much data again as fits into its memory, and that is less than a quarter of the memory of the server. | They give it more, up to that quarter, and restart it. |
| MariaDB may take too much of the memory | It may take more than 60 % of the memory of the server, and less than 8 GB are left for everything else. | They give it less, and restart it. |

A wrong clock is also a warning on the dashboard, because nobody can sign in once it is too far off. In the first minutes after a start of the server, nobody knows yet whether something sets it.

Each site can use at most 512 MB of the swap for its PHP and cron jobs together, and as much again for its SSH sessions. So one that wants too much memory cannot fill it for all others.

A restart of MariaDB takes all databases away for some seconds, so choose a quiet moment. The commands write the file `/etc/mysql/mariadb.conf.d/95-buffer-pool.cnf`. It is yours: neither the panel nor an update changes it. They test the configuration of MariaDB before the restart, and put everything back if MariaDB does not start. To go back later, delete it and restart MariaDB on the page **Server**.

If the disk has less than 6 GB free and there is no `/swapfile`, there are no commands for the swap. See [The disk is full](backups.md#the-disk-is-full) for how to make room.

**Hide** puts a recommendation that you do not want to follow below the others, and **Show again** brings it back. It also comes back by itself once the panel would recommend something else, for example because MariaDB needs twice as much by then, or if the same goes wrong again after it was right.

What the panel cannot find out, for example because MariaDB does not run, is named there as well. It does not count as in order.

## The time zone

The schedules of [cron jobs](cron.md) are in the time zone of the server. The page **Server** shows it under **State**. To change it, run this on the server, with a name such as `Europe/Warsaw` in place of `Area/City`:

```sh
sudo timedatectl set-timezone Area/City && sudo systemctl restart cron
```

`timedatectl list-timezones` lists all names. Without the restart, cron goes on in the previous zone. MariaDB takes the new one at its next restart.

The panel itself shows times in the time zone of your browser, except for those of cron jobs.

## Updates

Updates are installed by themselves every day, also those of the panel. You do not have to do anything.

Under **Pending updates**, the page **Server** shows what waits, and **Install now** installs it at once. Your own changes to configuration files stay.

If you want to choose the moment, for example because an update of MariaDB stops the databases for some seconds, choose **Turn off automatic updates** beside this source under **Automatic updates**. Its security updates wait then as well, until you install them on this page. Those of Debian itself cannot be turned off in the panel.

If an installation was cut off, the page offers **Finish the installation**.

### Where packages come from

| What | From |
|---|---|
| PHP | [packages.sury.org](https://packages.sury.org/php/) |
| nginx | [nginx.org](https://nginx.org) |
| MariaDB | [mariadb.org](https://mariadb.org) |
| The panel | its own repository, see [Checking what you install](installation.md#checking-what-you-install) |
| Everything else | Debian |

So a security update does not wait for a new version of the panel.

## Files of the panel

After an update, the panel writes its files on the server again, but never one that somebody has changed by hand. Such files are listed under **Files of the panel** on the page **Server**. **Write again** replaces one with that of the panel, and the change is lost. Those of a site are on the tab **Overview** of the site.

See [Settings of your own](own-settings.md) for changes that stay.

## The audit log

It says who has done what, from which address and with which result, in the panel and with the commands of the panel on the server. Open it with **Show the audit log** at the end of the page **Server**. Entries stay for at least a year. What else root does on the server is not in it.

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
