# Status on the command line

`simple-panel status` says what needs attention, without a browser. It is for a look in an SSH session, for scripts, and for a system that watches your servers and tells you when something is wrong. It only looks and changes nothing. If you have no such system, the server can [send you a mail](notifications.md) itself, but not while it is down.

## The whole server

Run this on the server:

```sh
sudo simple-panel status
```

It begins with everything that the **Dashboard** warns about, mostly in the same words, and with what it could not find out. What nobody has to be woken up for is only on the dashboard: that a change of the firewall did not succeed, and that a rule of the firewall closes a port that the server itself needs. Below that are the server, and one line for each site.

For more about one site, put its domain behind it. That also names cron jobs and backups of this site that have failed, and how the server is not as the panel has left it:

```sh
sudo simple-panel status example.com
```

It works while the web interface of the panel does not run, and says so then. It also says so if the agent does not run, which is the part of the panel that manages the server. Hardly anything else can be found out then, and each of these things is named.

## Your own site

The user of a site has the same command, without `sudo` and without a domain, in an SSH session, a cron job, a program or PHP:

```sh
simple-panel status
```

It shows only this site: PHP and its limits, memory and processes, what it takes of the disk, programs, Redis, cron jobs, what it reaches in the network, the certificate, the backups and what differs. It says nothing about other sites. If the reason for a problem of your site is only for the administrator to know, it says that there is a problem, and he sees the rest in the panel. What is wrong with the server as a whole is not in it.

Only a few answers are given within ten seconds, one after the other. So a script that asks all the time waits longer and longer.

## What a site reaches

The line **Network** of a site has "open" or "closed", and the exceptions of a closed one, see [What a site reaches](sites.md#what-a-site-reaches). An open site is no problem, so it changes no exit code. In the report about the whole server, all open sites together are one recommendation.

"closed by its settings" means that the server is to close the network, but that it is not certain whether the rules for that are in place. If something is wrong with them, that is among the problems. In the same way, "open by its settings" is a site that may still be refused something, because the rules could not be changed when it was opened. The user of a site always reads "by its settings": how the server is protected, only its administrator learns.

If something of your site cannot connect to a service, this line says whether the network is closed and what is allowed besides. It is changed in the panel, see [If something is refused](sites.md#if-something-is-refused).

## The exit code

| Exit code | What it means |
|---|---|
| 0 | All is well, or what is wrong is hidden on the dashboard |
| 1 | Something needs attention: one of the problems [below](#keys-of-problems), whether everything else could be found out or not |
| 2 | No problem is known, but something could not be found out. Or the command was used in a wrong way |

In the first minutes after a start of the server it can be 2, because it is not known yet whether the clock is set or which updates are pending, or because the panel is still looking at its files. The same goes for an update of the panel, and for an agent that finishes its work before it restarts. So have your monitoring system tell you of a 2 only if it stays like that for ten minutes, for example.

A cron job of a site that has failed is no problem of the server, as on the dashboard. The command for that site ends with 1 then. A backup of a single site that has failed is one for both. For the server, `names` of `backup-failed` has a place, which is `local` or `remote`, or sites. If a place is among them, the problem is about that place: the sites next to it could not be saved there, and may have a good backup in the other one. It is a `danger` for a place, and for sites that have no recent backup in any place. `last_success` and `failed` of a place do not count single sites; each site has its own, and `last_success` there also counts a backup that has everything that could be saved, for example without a database that MariaDB has lost.

What is only under way is no alarm either, such as a backup that takes long, an update that stops a service for some minutes, or a site that is being changed right now: the code stays 0 if nothing else is wrong. What cannot be said during that time is only in the [JSON](#for-other-programs), under `skipped`.

## For other programs

With `--json` the same comes as JSON:

```sh
sudo simple-panel status --json
```

| Field | What it has |
|---|---|
| `version` | 1. It only changes if a program that reads this would have to be changed as well. New fields can come at any time |
| `about` | `server`, or the domain of the site |
| `time` | When this was looked at |
| `status` | `ok`, `attention` or `unknown`, for the exit codes 0, 1 and 2 |
| `problems` | What needs attention: a fixed `key` from [the list below](#keys-of-problems), the `level`, which is `danger` or `warning`, the `site` or an empty text, `names` of what it is about, such as a program, a disk or the lines of a file, a `title`, a `text`, a `command` for the server if one helps, and `hidden`, which is `true` if somebody has hidden it on the [dashboard](server.md#the-dashboard). A hidden one does not count for `status` and the exit code |
| `unknown` | `what` could not be found out about which `site`, the `reason`, and `keys`: the problems that there could be without anybody knowing. If one of them was there before and is not among the `problems` now, that does not mean that it is gone |
| `skipped` | The same for what was not looked at because the answer would say nothing right now, such as whether the programs of a site run while its settings are being changed, or while the site is turned off. That is no trouble, so it does not count for `status` and the exit code. A program that remembers problems from one answer to the next has to look at these `keys` as well before it takes one for gone. The backups of a single site need care: here the `site` says which one it is, but among the `problems` it is one of the `names` of `backup-failed` |
| `server` | The version and the address of the panel, load, memory, disks, services, updates, backups, versions and recommendations. It is `null` if you ask about a site |
| `sites` | All sites, or the one that you ask about |

Each text is on one line. Times are in UTC, such as `2026-12-26T22:10:00Z`, and sizes in bytes. What is not known is `null` and never missing, and so is what there is not, such as `php` for a static site. The `state` of a site is `active`, `disabled`, `working` while it is being changed, when more than usual can be `null`, or `attention`. It is `missing` if the panel lists a site that the server does not have any more: then only its settings and its backups are there, and the rest is `null`. It is `damaged` if its files or its system user are gone. `differences` is `null` in the list of all sites, because it is only looked at for a single one. In the first minutes after the setup, the number of pending updates is `null`, because the server has not looked for any yet.

A program whose `state` is `unknown` is there, but it cannot be told whether it works or is paused.

`network` of a site has `closed`, which is `false` for an open one, its `exceptions` as texts, and `certain`. These are the settings that the server has. `certain` is `true` if the site was seen to be like that. It is `false` if the rules for that are not in place, if it is not known whether they are, or if the user of the site asks. If not even the settings are known, such as while the site is being changed, all of `network` is `null`.

The commands of programs and cron jobs are not in it, because they can have passwords in them. A cron job has the number that is in the address of its page in the panel. Its `result` is that of the last run that is recorded: `succeeded`, `failed`, `no result`, `running` or `never`. `certain` is `true` if it has missed no start since then. It is `false` if one is missing, and if nobody can tell, for example because cron was started or the jobs were written after the job was due. The tab **Cron** shows no green word then, and the text of the command says that a start may be missing.

### How large a site is

`disk` says what a site takes of the disk: all of it in `bytes`, which is the sum of the files, databases, logs and Redis. The server counts that every night, and whenever somebody opens a page of the panel that shows it. `counted` says when that was. With `at_least`, something could not be counted, for example because the site has closed a directory, or the last attempt to count it has failed. It is `null` for a site that was not counted yet.

`backup_bytes` is the size of a site with its databases in its last backup. It can be smaller, because a backup has no logs, no Redis and no temporary files.

The disks of the server have the number of `files` as well, and how many there can be: a disk without room for another file is as full as one without space. Both are `null` if the file system has no fixed number.

## An account that may only look

A monitoring system needs no account with all rights. These commands create the user `watch`, which can run the command above and nothing else as root. Run them on the server. In the third one, put the public key of the monitoring system in place of `ssh-ed25519 AAAA`:

```sh
sudo useradd --system --home-dir /var/lib/watch --shell /bin/sh watch
sudo install -d -m 755 /var/lib/watch /var/lib/watch/.ssh
echo 'restrict,command="sudo simple-panel status --json" ssh-ed25519 AAAA' | sudo tee /var/lib/watch/.ssh/authorized_keys
echo 'watch ALL=(root) NOPASSWD: /usr/bin/simple-panel status, /usr/bin/simple-panel status --json' | sudo tee /etc/sudoers.d/simple-panel-watch
sudo chmod 440 /etc/sudoers.d/simple-panel-watch && sudo visudo -c
```

The key gets the JSON at each login, and nothing else, whatever the other side asks for. The exit code comes over SSH as well:

```sh
ssh watch@ADDRESS
```

If your firewall lets only some addresses reach SSH, let that of the monitoring system in as well, for example with `sudo ufw allow from 192.0.2.9 to any port 22 proto tcp`. The page **Firewall** leaves the port of SSH to the setup.

To take it back, run `sudo rm -r /var/lib/watch /etc/sudoers.d/simple-panel-watch && sudo userdel watch`. If `userdel` says that a process still uses the account, its last login has ended only seconds ago: run `sudo userdel watch` a moment later. It can do nothing any more by then.

### Nagios and what works like it

These systems take 1 for a warning, 2 for critical and 3 for unknown. This script gives them that: critical if one of the problems is a `danger`, such as a service or the agent of the panel that does not run, a warning for other problems, and unknown if something could not be found out. Put it for example into the file `/usr/local/lib/check-panel` on the monitoring system:

```sh
#!/bin/sh
report=$(ssh watch@ADDRESS)
case $? in
0) echo "All is well"; exit 0 ;;
1) ;;
*) echo "Something could not be found out"; exit 3 ;;
esac
case $report in
*'"level": "danger"'*) echo "Something is wrong, see the dashboard"; exit 2 ;;
esac
echo "Something needs attention, see the dashboard"
exit 1
```

If `ssh` does not reach the server, that is unknown as well. A problem that is hidden on the dashboard brings no alarm by itself, but if there is another one, a hidden `danger` makes it critical here.

## Keys of problems

The title of a problem can change with a new version of the panel. Its key does not. Its `text` depends on the state: with `disk-full` it can name the site that has grown the most (from 99 % on, `names` has "/ is full" next to the path), and with `nginx-config` whether the sites go on until nginx next starts, or nginx has stopped already and nobody reaches them.

| Key | What it means |
|---|---|
| `panel-stopped` | The web interface of the panel does not run |
| `agent-stopped` | The agent, which manages the server, does not run or does not answer |
| `nginx-config` | Nginx cannot start again with its present files |
| `service-down` | A service does not run, or does not come to the end of its start |
| `service-off` | A service does not run, because somebody has turned it off |
| `service-disabled` | A service runs, but does not start again with the server |
| `service-missing` | A service is not installed |
| `service-replaced` | Another package has taken the place of cron |
| `service-old-program` | A service still runs the program from before an update |
| `network-rules` | The rules for what sites reach in the network are missing or out of date, or it is not known whether closed sites wait for them |
| `network-idle` | Sites with a closed network do not start |
| `network-loose` | Sites with a closed network could start without the rules |
| `network-waited` | Sites with a closed network did not start with the server |
| `disk-full` | A disk is almost full |
| `reboot-needed` | The server has to be restarted for an update |
| `clock` | Nothing sets the clock of the server |
| `kernel-guard` | The kernel does not keep sites from opening ports or unusual kinds of sockets, or from the sockets of each other, the module for one of these kinds is still loaded, a site hears what the server starts, sites ran without all this since the server has started, or an account of a person is kept from what only sites should be |
| `ssh-exceptions` | SSH makes exceptions for some connections |
| `ssh-old-config` | The SSH server has not read its files since somebody has changed them |
| `ssh-other-port` | The same, and these files have another port than the one at which it listens, or nobody can tell |
| `ssh-config` | The SSH server cannot read its configuration |
| `ssh-down` | No SSH server runs |
| `ssh-sites` | Nobody gets into sites over SSH, because it is not certain that the SSH server keeps them apart |
| `firewall-off` | There is no firewall, or it is off |
| `firewall-open` | The firewall lets in whatever no rule is about |
| `backup-none` | The server makes no backups |
| `backup-unscheduled` | No backup is scheduled |
| `backup-old` | The last backup in a place is too old, or there never was one |
| `backup-failed` | The last backup in a place, or of single sites, did not succeed |
| `backup-damaged` | The last check of a place has found a problem |
| `backup-not-expiring` | No old backup is deleted in a place |
| `backup-no-remote` | The backups are only on this server |
| `certificate-missing` | A certificate is missing or cannot be read |
| `certificate-expired` | A certificate has expired |
| `certificate-ends` | A certificate ends soon, and should have been renewed |
| `certificate-not-real` | A site still waits for its certificate from Let's Encrypt |
| `site-missing` | The server does not have a site any more |
| `site-damaged` | The files or the system user of a site are gone |
| `site-unfinished` | The creation, the last change, the deletion or a restore of a site was cut off |
| `site-unknown` | A record of a site on the server cannot be read |
| `site-failed` | The last change of a site failed or was interrupted |
| `site-differs` | A site is not as the panel has left it |
| `site-attention` | Something else about a site needs somebody |
| `php-old` | A site runs a version of PHP that is at its end of life |
| `cron-failed` | The last run of a cron job has failed |
| `cron-stopped` | No cron job of a site starts at its time, systemd reports a problem with one, or one was due and no run is recorded |
| `redis-down` | An instance of Redis does not run |
| `redis-full` | An instance of Redis takes no new data |
| `redis-almost` | An instance of Redis that must not lose anything is almost full |
| `redis-differs` | An instance of Redis is missing, was not removed, or has other settings than in the panel |
| `program-broken` | A program ends with an error right after each start, or cannot be started |
| `program-stopped` | A program does not run although it should |
| `program-paused` | The site has paused a program |
| `program-differs` | A program is missing, was not deleted, is not known to the panel, or has other settings than there |
| `files-outdated` | Files of the panel are still those of an earlier version |
| `files-changed` | Somebody has changed files of the panel by hand |
| `files-attention` | Something else about the files of the panel is not as it should be |
| `email-pending` | Let's Encrypt may still have the earlier e-mail address |
| `notify-failed` | No mails about problems go out |
| `notify-stopped` | Nobody looks for problems to send a mail about |
| `updates-unknown` | It is not known which updates are pending |
| `updates-off` | Updates are not installed by themselves |
| `updates-overdue` | Security updates of Debian have been waiting for days |
| `updates-held` | Updates are held back |
| `updates-failed` | The last installation of updates did not succeed |
| `packages-broken` | Packages are only half installed, or do not go together |
| `packages-stuck` | A script of a package has been running for a long time |
| `repository` | The list of a repository cannot be read, or its key cannot be renewed |
| `repository-changed` | A repository was changed on the server |
| `repository-key` | The key of a repository ends |
| `updates-not-seen` | The server has not looked for updates for days |

One key can come several times, for example for each site whose certificate ends.
