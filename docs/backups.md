# Backups

SimplePanel backs up every site once a day from the start. This page says what is in a backup, how to keep backups outside of the server, and how to get your sites back. **If something is lost right now, go to [Recovery](recovery.md).**

Two things are worth doing right after the setup:

1. Keep the **recovery key** somewhere else than on the server, for example in your password manager. The setup shows it at its end. Nobody can read a backup without it, not even you.
2. Add a **remote place** with `sudo simple-panel backup setup`. Backups on the server itself help against mistakes, but not against a broken disk or somebody who takes the server over.

## What is in a backup

A backup is made for each site by itself, so you can restore one site without touching the others. It has:

- all files in `/var/www/DOMAIN`, including hidden ones and links;
- each database of the site in MariaDB and PostgreSQL that the panel lists, as it was at one moment, with its tables, views, triggers, routines and events;
- the settings of the site: domain, aliases, whether visitors are sent to the main domain, PHP version and limits, the target of a proxy and whether its certificate is checked, redirects, passwords for visitors (as hashes), blocked addresses, whether only Cloudflare may connect, HTTP/3, the names of the extensions that were added to its PHP version, the settings of its Redis, cron jobs, programs and SSH keys;
- the certificate that you have uploaded or that Let's Encrypt has issued, with its key;
- the hashes of the database passwords, so that the password in the configuration of your application still works after a restore.

With every backup of everything, the panel saves itself as well: its database, `/etc/simple-panel` and your own nginx directives in `/etc/nginx/simple-panel.d`. These are there for you to look things up. No command puts them back, see [Reading a backup without the panel](recovery.md#reading-a-backup-without-the-panel).

## What is not in a backup

- The directory `.sp` in a site, which belongs to the panel: PHP sessions, unfinished uploads and the output of cron jobs. The output of [programs](programs.md) is in no backup either. After a restore, visitors have to log in again.
- The data in the [Redis](redis.md#backups-and-restores) of a site: its cache, and jobs and sessions if it has them there.
- What a site has changed in its PostgreSQL besides the databases that the panel lists: a database that it has made there by itself, another user, or a setting by `ALTER SYSTEM`.
- Logs.
- Accounts of the panel, rules of the firewall and [direct access](databases.md#direct-access) to databases are not restored. On a new server, you create your account, open your ports and turn on direct access again.
- SSH keys that you have written into the file of a site by hand and that the panel cannot store, for example with options such as `from=`. The SSH tab of the site shows them.
- Files that nobody could open, because their paths have more than 4096 characters. The panel says how many there were.
- Views that use something which does not exist any more, and the history of system-versioned tables.
- Extended attributes and access control lists. Everything belongs to the user of the site after a restore. A file that had two names (a hard link) becomes two files, and a file with holes needs its whole size on the disk.

What changes while a backup runs is in it as it was when its turn came. The files and each database of a site are therefore from slightly different moments.

## Where backups are, and for how long

| | On the server | Remote |
|---|---|---|
| Place | `/var/backups/simple-panel` | S3 or SFTP, added by you |
| Set up | by the setup | `sudo simple-panel backup setup` |
| How often | every day at about 2 o'clock; every 1, 6, 12 or 24 hours with **Change** beside **Next backup** | together with the local one |
| Kept for | 14 days, and then one of each of the last 8 weeks and 12 months, unless you say something else | the same, unless you chose `--append-only` |

If one place fails, the other one goes on. The **Dashboard** and **Backups** pages show which place failed, warn if there is no remote place and report damage found by the weekly check.

### What the page Backups says

Under **State**, each place has one word that says how it is:

- **In order**: the last backup of everything has succeeded and is recent, and the last check has found nothing.
- **Failed**: the last backup of everything did not succeed or was cut off, the weekly check has found a problem, or a site could not be saved. The reason is at the top of the page, or below **Sites with a problem** if it is about single sites. **Open** leads to the tab **Backups** of the site, where you can start a backup of it or restore an earlier one.
- **Too old**: the last one that succeeded is too long ago, or none has ended although the server has used the place for long enough. If the server was off for some time, a new one begins by itself.
- **No backup yet**: the first backup of everything is still to come.
- **Not known**: the server cannot tell everything that this needs, for example because its clock is or was wrong, because there was no check for three weeks, or because the settings of the remote place cannot be read. The top of the page says so as well. `sudo simple-panel setup` sets the clock, and `sudo simple-panel backup setup` makes new settings for the remote place.

If no old backup is deleted in a place, a warning above its name says why.

**Recovery key**, further down, has the command that shows the key as long as the server works, in case nobody has written it down.

The tab **Backups** of a site says the same for that site alone: **Saved** means that its last backup in a place has everything and is recent.

### When a backup fails

The **Dashboard** tells apart whether a place has failed or single sites, and [the mails](notifications.md) do as well:

- **A place:** nobody can reach it, none of several sites could be saved there, there was no room, even if only for one site, or something of the panel itself was not saved. This is urgent.
- **Single sites:** one warning names all of them, with the place and the reason, for example a table that cannot be read or a database that the server does not have any more. Their earlier backups stay, and the next backup of everything tries it again. To do that at once, choose **Back up now** on the tab **Backups** of the site.
- **Sites that have no recent backup anywhere:** this is urgent as well. What is recent depends on how often you back up, see below.

A site that is new and was not saved yet is no problem: the next backup of everything has it. The warning goes away with the next backup of the site that succeeds in the same place, whoever has started it.

If the server was off for some time, it makes a backup by itself then, and the panel does not call a place too old before that has ended. Otherwise it warns when two backups in a row are missing in one of the places: after 12, 24 or 48 hours if you back up every 6, 12 or 24 hours. If you back up every hour, it warns after 6 hours, because an upload can take that long. The **Dashboard** uses the same limit for how long the server has been running without a first backup in that place.

All places are used one after the other: first every site is saved on the server, then every site in the remote place. So no site waits for the upload of another one before it is saved on the server. But a new run begins only when the last one has ended: while a remote backup runs, no new local one starts. A slow upload to the remote place therefore delays the next backup of every site, also the one on the server: if your uploads take hours, there are fewer local backups than you have chosen.

What stays, for each site by itself:

- everything from the 14 days before its newest backup, and
- the newest backup of each of the last 14 days, 8 weeks and 12 months that have one.

So if the backups of a site stop working, or if the whole server is lost, the old ones stay, however old they get. When they start again after a long pause, or on a new server, the first new one does not push the old ones out: each day with a new backup takes the place of one old day. A backup that a restore has made of the state before it counts for a day only if that day has no other.

### Keeping backups for longer

Say how many days, weeks and months you want, for example more days:

```sh
sudo simple-panel backup retention --days 30 --weeks 8 --months 12
```

That counts for the server and for the remote place alike:

- What you leave out stays as it is, so `--days 30` alone changes nothing about the weeks and months. `--weeks 0 --months 0` ends them. There are at least 3 days.
- Before any backup goes, the command says how many go in each place and from when the oldest is, and asks. Those on the server go at once, those in the remote place with the next backup of everything. The newest backup of every site that is on the server stays in any case.
- It always asks about a place that already had backups when you connected it. Until you have said how many are to be kept, nothing is deleted there.
- The present week and month count as soon as they have a backup: if there is one in every month, 12 months go back in December to the last one of January. A week begins on Monday, and all times are UTC.
- A day, week or month without any backup does not count. So the old ones also stay if the server was off for long or was lost.
- Nothing comes back that is gone already: the weeks and months fill up from now on.

**In a script, always give `--yes`.** Without a terminal and without `--yes` the command stops at its question and changes nothing.

To see only for how long backups are kept, how many there are in each place, and from when the oldest is, run this. It changes nothing:

```sh
sudo simple-panel backup retention
```

### When all backups of a site go

Only for a site that was deleted in the panel or with `simple-panel site delete`, all backups go in the end, **also those of weeks and months**: once the last one, which was made for the deletion, is older than the days, which are 14 unless you have changed them. Until then the rules above hold for it as well. If that last backup did not reach the remote place, for example because it was down, the older ones stay there until you remove them, see [below](#removing-backups-by-hand). The same is true everywhere if you delete a site with `--without-backup`, and then `backup restore --all` on a new server also brings the site back.

If you use the name of a deleted site again before that, for example for another customer, the backups of the earlier site count as those of the new one and stay with them. With 12 months, some of them stay until 12 later months have a backup, which is about a year. If they must not, [remove them by hand](#removing-backups-by-hand) before you create the new site.

Nothing expires while the clock of the server is not synchronized, or if there are backups from the future: with a wrong clock, a good backup looks old. The page **Backups** says so. Only what you ask for yourself with `sudo simple-panel backup retention` is deleted on the server nevertheless, because a full disk may need it, and the command says that.

Backups on the server leave 5 % of its disk free (at least 1 GB and at most 10 GB). When one would need more, it stops with an error, removes what it has written so far and leaves the earlier backups alone. Remote backups go on until a fifth of that is left, because only the dumps of the databases need room on the server, and only for a moment.

The panel can start backups, change how often they run and restore a site, also one that was deleted. Somebody has to confirm each restore with a new code. The panel cannot delete a backup, shorten how long they are kept or turn them off. Only root can do that on the server. So somebody who gets into the panel, but not onto the server, cannot destroy your backups at once. But he can delete a site or ruin it, and then its backups expire as described above. That is the time you have to notice it: 14 days, or what you have set with `--days`, and never less than 3. Weeks and months give you longer for a site that he has ruined, but not for one that he has deleted. He can also bring back a deleted site that still has a backup, and read its files and databases then. If that must not be possible any more, [remove its backups by hand](#removing-backups-by-hand), in each place.

### If you want no backups

Keep them if there is room, also beside a copy of the whole machine that your provider makes: from that one, a single site or a deleted database is hard to get back, and here it takes a few clicks. If you want none all the same, turn them off on the server:

```sh
sudo systemctl disable --now simple-panel-backup.timer
```

Later runs of the setup leave that as it is, as the only thing that they do not turn on again, and `sudo systemctl enable --now simple-panel-backup.timer` turns them on again. Backups that are there already stay until you [remove them](#removing-backups-by-hand). The dashboard then warns that no backup is planned, and some days later that the last one is old. Choose **Hide** beside each of these warnings, and no mail reminds you of it. The same helps if backups on this server are enough for you, and the dashboard misses those in a remote place. The panel itself cannot turn backups off, on purpose: whoever gets into it must not be able to do that.

## A remote place on S3

Any provider with an S3 interface works. You need a bucket, which must exist, and an access key that may read, write and delete in it. Use a bucket or at least a directory (prefix) of its own for each server: two servers must never share one.

```sh
sudo simple-panel backup setup
```

The command asks for the endpoint, the bucket, the directory and the keys, tests them and creates the repository. It has the same recovery key as the backups on the server. If there is nothing at the place yet, it asks before it creates the repository. Then make the first backup, which takes the longest, and look at the result:

```sh
sudo simple-panel backup run
sudo simple-panel backup list
```

As long as the server has no site, the list says when the panel itself was saved last in each place.

A site may take 6 hours in each place, or longer if you say so with `sudo simple-panel backup limit --hours 24`. If the first backup of a large site needs more than that over your line, it is given up, but the next one goes on where it stopped.

To set it up from a script, use flags. Keys are never given as arguments, because every user of a server can see those, but in a file with the access key on the first line and the secret key on the second. A script is not asked whether the repository is to be created:

```sh
sudo simple-panel backup setup --non-interactive --s3-endpoint https://s3.eu-central-1.amazonaws.com --s3-bucket my-backups --s3-prefix server1 --s3-credentials-file /root/s3-keys
```

## A remote place over SFTP

You need an account on another server that you reach with SSH. The panel makes a key of its own for it.

```sh
sudo simple-panel backup setup
```

Choose SFTP and enter the place as `USER@HOST:DIRECTORY`. A directory without a `/` at its start is in the home directory of the user. The command then:

1. shows the fingerprint of the other server. Compare it with what your provider says before you answer `yes`;
2. prints a public key. Add this line to `~/.ssh/authorized_keys` of the user on the other server, and press Enter;
3. tests the login and creates the repository.

In a script, use `--sftp backup@storage.example.com:panel/server1 --sftp-port 22 --sftp-fingerprint SHA256:...`. The first run prints the key and fails, because nobody has added it yet. Add it and run the same command again.

## Changing or giving up the remote place

The page **Backups** says where the present one is. To use another place, run `sudo simple-panel backup setup` again: the new one takes the place of the present one. To have no remote place any more, run:

```sh
sudo simple-panel backup forget-remote
```

In both cases, nothing is deleted at the previous place, and nothing expires there any more. Keep the recovery key as long as you may need those backups, and delete them there yourself once you do not. The command says which key that is and what else is left to do, such as deleting the access key at your provider. To come back to the place, run the setup again. A script has to give `--yes` to `backup forget-remote`.

## If somebody takes the server over

Whoever is root on your server has the keys to the remote place too. Then only the storage itself can protect the backups. Do one of these, best together:

**Versioning with object lock (recommended, S3 only).** Turn on versioning for the bucket, and object lock with a default retention of, for example, 30 days. A deleted or overwritten object then stays as an older version, which nobody can remove before its time, not even with your access key. The panel works as usual. Add a lifecycle rule that deletes non-current versions after the same time, or the bucket grows for ever. To use the backups after an attack, copy the bucket as it was before that into a new one, for example with `rclone copy --s3-version-at "2026-12-20" ...`, and recover from there.

**An append-only key (S3).** Give the server a key that cannot delete backups, and run the setup with `--append-only`. The server then never deletes anything there, and that stays so until you run the setup with `--append-only=false`, or connect the place to another server, which has to be told again. Even then, nothing is deleted there until you say how many backups are to be kept, with `sudo simple-panel backup retention`. The key needs `s3:ListBucket` and `s3:GetBucketLocation` for the bucket, `s3:GetObject` and `s3:PutObject` for everything in the directory, and `s3:DeleteObject` only for `locks/*` in it. `s3:PutObject` can still overwrite objects, so versioning is needed here as well. Nothing expires by itself then. Remove old backups from time to time from your own computer with a key that may do that. First look for backups in which files are missing:

```sh
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY snapshots --host simple-panel-incomplete
```

If there are any, each has the ID of such a backup in its tag, after `incomplete=`. Remove those backups first and then what names them. Otherwise one of them can count as the newest backup of a site, and the good ones before it would go:

```sh
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget ID ID ...
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --host simple-panel-incomplete --unsafe-allow-remove-all
```

Then remove the old ones:

```sh
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --group-by host --keep-within 14d --keep-daily 14 --prune
```

Leave out neither of the two: with `--keep-within` alone, the first new backup after a pause of two weeks would take all earlier ones away. To keep one of each of the last weeks and months as well, add `--keep-weekly 8 --keep-monthly 12`. While you do any of this, no backup may run on the server, because its restic and yours could get into each other's way. Run `sudo systemctl stop simple-panel-backup.timer` there before, look that the page **Backups** shows no running backup, and run `sudo systemctl start simple-panel-backup.timer` afterwards.

**SFTP** has no such protection of its own: who can write can also delete. Use a storage that makes snapshots which cannot be deleted with this account, or another server that copies the directory away regularly.

In any case, keep the recovery key and the login of your storage provider away from the server.

## A copy of the server

If you make a second server from an image or a snapshot of your provider, for example to try something, it uses the same remote place as the original: both save under the same names, and each takes the locks of the other for its own. A copy also makes up for a backup that it has missed, within about half an hour after its first start. So run this on the copy **right after the first start**, or while it has no way to the internet yet:

```sh
sudo systemctl disable --now simple-panel-backup.timer
sudo systemctl stop simple-panel-backup.service
sudo simple-panel backup forget-remote --yes
```

If the copy is to have remote backups as well, run `sudo simple-panel backup setup` there with a directory of its own. The first command also turns off the backups on the copy itself; `sudo systemctl enable --now simple-panel-backup.timer` turns them on again.

## Restoring a site

In the panel, open the site, then **Backups**. Choose a backup and whether you want the files, the databases or both, then **Continue**, and confirm it with a code. The panel first makes a backup of the present state, so you can go back. The site works while the backup is fetched and is off only for a moment at the end. If anything fails, the site stays as it was.

**What changes in the site after that backup has begun, until the site is stopped at the end, is lost**, as far as it is in what you restore: new orders, registrations and uploads are neither in the backup of the present state nor in the restored site. With a large site or a slow line, that can be an hour. If that matters, disable the site under **Settings** before you restore it, and enable it again afterwards. Its visitors then get an error, and its PHP, cron jobs and programs stop, so nothing changes any more. Only an open SSH session, an SSH key or a program that you run outside of the panel still can.

When files are restored from the remote place, the whole backup of the site is first copied to the server and deleted again as soon as it is unpacked. For that time it needs room there a second time, at most as much as the files and dumps have. If there is not enough, the restore reads the remote place directly and says so: that works as well, but with many small files it takes much longer.

The tab also shows how the last restore of the site went. That matters if the panel or its agent is restarted meanwhile: a restore that has begun goes on by itself, although its job has ended. One that was still waiting for a backup of the site to end does not begin any more, so start it again.

If you restore the databases, all tables in them are those of the backup. A database that was deleted since then comes back, and one that is not in the backup stays. If the site has Redis, it is emptied, because jobs and sessions in it would not go together with the databases.

If a database in PostgreSQL is among them, or the site has one there now, a restore of the databases gives the site a new PostgreSQL:

- **What the panel does not list is gone,** whoever has added it, also somebody who has broken into the site: another database, another user, a right that the user of one database had in another one, or a setting of the whole PostgreSQL.
- **A database that is not in the backup is taken over** as it is when the restore comes to it. What is written into it from then on until the site is stopped is lost.

As long as the restore goes on, nobody can create or delete a database of the site, or give one a new password.

If the site has [programs](programs.md), a restore gives them 30 seconds to finish what they are doing, and then cuts it off. They start again at the end, with the files and databases of the backup. One that the site has [paused](programs.md#pausing-a-program-from-the-site) stays so. If a job must not be cut off, switch the program off before, and begin once it is "Off".

If you restore only the files, the databases keep their content but get the passwords of that time again, because the configuration in the files has those. The same holds if you restore both. So if you have changed such a password since then because somebody else knew it, change it again after the restore, with **New password** on the tab **Databases**, and enter the new one in the configuration. Settings, cron jobs, programs, SSH keys and Redis with its data stay as they are. So does [what the site reaches in the network](sites.md#what-a-site-reaches). What somebody has changed by hand in the files that the panel writes for a site, such as its virtual host, stays as well if you restore only the files or only the databases. So does a deleted table of the cron jobs, while other files that are gone are written again. A restore of both writes all of these files again, as if you applied the site.

The same on the server:

```sh
sudo simple-panel backup list --site shop.example.com
sudo simple-panel backup restore --site shop.example.com                             # the newest one that no restore has made
sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd --files # only the files of an older one
```

`--no-safety-backup` leaves out the backup of the present state, for example because the disk is full.

After a restore, "the newest one" is still the last ordinary backup, and not the one of the state that the restore has replaced. The command says so. To go back to that state, give its ID.

Once a site was restored, a backup of it as it is now begins by itself in the background. Another restore, or the deletion of the site, waits until it has ended. If you have chosen the wrong backup and do not want to wait, the job says how to end it. When that has ended, "the newest one" is this state, also for `backup restore --all` on a new server. If it fails, for example because the disk is full, the restore has succeeded nevertheless, and the page **Backups** shows the reason. `backup restore --all` leaves this to the next backup of all sites.

### A site that was deleted

The panel makes a last backup before it deletes a site, and does not delete it if that fails. What the site writes after that backup has begun, until the site is stopped, may not be in it; with a large site and a slow line, that can be an hour. A deletion that has begun goes on by itself, also if the panel is restarted meanwhile and its job was cut off: the page of the site says so. Until that backup expires, it brings the site back.

In the panel, open **Backups**. The list **Not on this server** has all such sites, also those of an earlier server. Choose **Restore** beside the site, then the backup, and confirm it with a code. If the panel still lists the site, its tab **Backups** has the same form. If the site was empty or broken when it was deleted, choose a backup from before that.

All of the site comes back as it was in that backup: files, databases with their passwords, settings, certificates, cron jobs, programs and SSH keys. Think of what that means before you confirm it:

- Its Redis comes back empty, if it had any.
- Its programs and enabled cron jobs run again, for example to send mail, also a program that was paused.
- It has the exceptions for the [network](sites.md#what-a-site-reaches) of that time again. The question before the restore names them. For a [reverse proxy](sites.md#a-reverse-proxy) it also names the application of that time, which gets the requests again. For that the panel reads the backup, which can take a minute and a half if it is in the remote place. If it cannot be read, the question says so, and you can bring the site back all the same. If this is another server than then, look at the tab **Network** afterwards: port 3000 or `10.0.0.5` can be something else here. A server that [cannot load the rules](server.md#the-rules-for-the-network) for the network does not bring back a site.
- The SSH keys of that time let people in again, also a key that you have deleted since then. Look at the tab **SSH** afterwards.
- The databases have the passwords of that time, also if you have changed them since then because somebody else knew them. In that case choose **New password** on the tab **Databases** afterwards, and enter the new one in the configuration of the application.
- If somebody had broken into the site, take a backup from before that.

If the panel still listed the site with other settings, cron jobs, programs, SSH keys or Redis, those of the backup take their place. A site that is on the server is never replaced in this way: if it has come back in the meantime, or if another site has its name or one of its other names by now, the panel says so and changes nothing. As long as the restore waits or runs, no other site can get the name. If a restore fails or is cut off, nothing of the site stays on the server, and you can start it again. If only the panel or its agent is restarted, a restore that has begun goes on by itself, and the site shows up once it is complete.

The same on the server:

```sh
sudo simple-panel backup restore --site shop.example.com
```

If there are older backups, the command names the last one before the deletion. `sudo simple-panel backup list --site shop.example.com` shows all, and `--snapshot` with its ID restores another one. The site shows up in the panel by itself when you open the **Dashboard** or **Sites**. If the panel still lists it with other settings, the page of the site says so and offers to apply those.

`--site` is what a site is called now. If another site has got the name of the deleted one meanwhile, `--site` means that other site. Then use `--first-name shop.example.com` in its place, with the name under which the deleted site was created: its backups stay under that name, and `sudo simple-panel backup list` shows it.

To delete a site without a last backup, run `sudo simple-panel site delete shop.example.com --without-backup`. It asks for the name of the site; a script has to give `--yes`. The panel goes on listing a site that was deleted with this command, as "Not on the server". Its page leads to the restore if there is a backup, deletes the site there as well, or creates it anew and empty once you confirm that with a code.

## Removing backups by hand

The panel has no command for this. To remove all backups of a site that is not on the server any more, for example from the storage on the server:

```sh
sudo flock /run/simple-panel-backup-local.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel forget --host old.example.com --unsafe-allow-remove-all --prune
```

`flock` keeps the backups of the panel away meanwhile. Always use it when you change something in this directory.

For the remote place, open a shell of root with `sudo -i`, and take the address that the page **Backups** shows. On S3, set the keys first, and `AWS_DEFAULT_REGION` as well if you have given a region to the setup:

```sh
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
flock /run/simple-panel-backup-remote.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/remote.key restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --host old.example.com --unsafe-allow-remove-all --prune
```

Over SFTP, restic has to log in as the panel does, with its key and its list of known servers:

```sh
flock /run/simple-panel-backup-remote.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/remote.key restic -r sftp://USER@HOST:22/DIRECTORY -o sftp.args="-F none -i /etc/simple-panel/backup/sftp_key -o IdentitiesOnly=yes -o UserKnownHostsFile=/etc/simple-panel/backup/sftp_known_hosts" forget --host old.example.com --unsafe-allow-remove-all --prune
```

This needs a login that may delete there. If your storage keeps deleted objects, for example because of object lock, they are only gone once their time is over. The panel goes on listing the backups until the next backup of all sites.

## When something goes wrong

- **"accounts.json is missing or damaged"**: this file says which account belongs to which site. The sites go on, but the panel can neither change their settings nor create, delete or back up one until it is there again:

  1. Take it from the last backup of the panel. If there is none yet, make the directory with `sudo mkdir -p /root/panel-backup/panel`.

     ```sh
     sudo env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel restore latest --host simple-panel --target /root/panel-backup
     ```

  2. Find out which number is next. Sites may have been created and deleted since that backup, and a new one must not get the number of one of them, with files that it has left. This looks at all files, accounts and processes and prints the number, which can take some minutes. If the server has disks that are not mounted right now, mount them first.

     ```sh
     { sudo find / \( -path /proc -o -path /sys \) -prune -o -printf '%U\n%G\n'; cut -d: -f3 /etc/passwd /etc/group; ps -eo uid=,ruid=,suid=,gid=; sudo grep -oE '"(Next)?UID": *[0-9]+' /root/panel-backup/panel/accounts.json; } | grep -oE '[0-9]+' | awk '$1 >= 20000 && $1 < 29999 && $1 > n { n = $1 } END { print n ? n + 1 : 20000 }'
     ```

  3. Open the file and write that number behind `NextUID`, always.

     ```sh
     sudo nano /root/panel-backup/panel/accounts.json
     ```

     A site that was created after that backup is not in it. Add it to `Users`, or the panel neither changes nor deletes it, and creates no other one. `grep '^sp_' /etc/passwd` lists all sites, each with its user, its number and, below `/var/www`, its domain. With one site, the whole file is:

     ```json
     {"NextUID": 20001, "Users": {"sp_example_com_a379a6": {"Domain": "example.com", "UID": 20000}}}
     ```

  4. Put it in its place.

     ```sh
     sudo install -m 600 /root/panel-backup/panel/accounts.json /var/lib/simple-panel/accounts.json
     sudo rm -r /root/panel-backup
     ```

     If the panel still says that the file is damaged, something in it does not fit, such as a number that is there twice. `sudo simple-panel setup` names the reason at its end.
- **"The disk with ... has only ... free"**: no earlier backup was removed, and remote backups go on for a while. See [The disk is full](#the-disk-is-full).
- **"No answer within 1m"**: the remote place cannot be reached or refuses the keys. The rest of the message says which. Run `sudo simple-panel backup setup` again to change them.
- **"... is locked by others"**: a program that uses the place has left a lock there, most likely because it was killed. The panel removes its own locks by itself, but not those of others, because they may be at work. The message has the name of the other server and says when it was there last. If that server is gone, run `sudo simple-panel backup unlock`. The same command removes a lock that is damaged. If it still runs, it must not use this place: turn its backups off first. With restic by hand, `restic unlock` does the same.
- **"The backup got no further for 30 minutes" or "was not done after 6 hours"**: the backup of this site was given up, so that the others have their turn, and it comes last next time. Something in the files of the site may keep restic waiting, such as a named pipe that is put in the place of a file, or there are files with holes of many terabytes; `sudo find /var/www/DOMAIN -type p` and `sudo find /var/www/DOMAIN -size +100G` find them. Delete them over SFTP or SSH as the site, and do not paste their names into a shell of root: the site has chosen them. If the site is that large or your line is that slow, allow more time with `sudo simple-panel backup limit --hours 24`. The price is that no other backup starts as long as this one runs, also on the server. So for a large first upload, set the limit back afterwards: `sudo simple-panel backup limit --hours 6`.
- **"The clock of this server is not synchronized"** or **"have a time in the future"**: new backups are made, but none expires, so the disk fills slowly. `sudo simple-panel setup` turns on the program that sets the clock. If the clock is right and only some backups have a wrong time, the message has the command that tells the panel so.
- **"A backup, a restore or another setup is running on this server"**: `sudo simple-panel backup setup` changes the remote place only while nothing uses it. Run it again once that has ended; the page **Backups** shows it.
- **"There is another repository now than the one that was set up"**: somebody has put other backups in the place of those that the panel knows, for example from an old disk. The message has the command that makes the panel use them.
- **"A restore of ... needs the database ..."**: a restore keeps the names of its databases and of their users for itself until it has ended. Wait for that, or choose another name.
- **One site fails, the others do not**: the **Dashboard** and the page **Backups** name it with the reason. Its earlier backups stay, see [When a backup fails](#when-a-backup-fails).
- **"MariaDB does not have the database ... any more"**, or the same about PostgreSQL: the site itself has deleted it, which its database user may do. New backups have everything else. The last one that has the database stays until you decide: restore the databases of the site from it, or delete the database in the panel if it can go.
- **"... it has more tables than PostgreSQL can lock at once"**: a backup needs a lock for each table and index of a database, and there is room for about 15000 tables. The message has the line that makes more room, and where it goes. It counts for the PostgreSQL of every site and takes 10 MB of memory for each, so it is not there from the start.
- **A timer that is off, or a repository that is gone**: `sudo simple-panel setup` can run at any time. It starts the backups again unless you have turned them off, makes a new repository if there is none, and says so.
- **A check has failed**: something in the repository is damaged. Move the directory `/var/backups/simple-panel` away and run `sudo simple-panel setup`, or use another directory for the remote place, so that new backups are good. Keep the old repository: most of it can still be read.
- **A backup was cut off**, for example because the server was restarted: what it had not come to has only its earlier backups. The next backup of everything makes up for it. To do that at once, choose **Back up everything now** on the page **Backups**.
- **A restore was cut off**, for example because the server was restarted: the panel puts the site back as it was within a minute after the start.
- **"... could not all be created again"** after a restore that failed: the tables and files are as before, but MariaDB has refused one of the views, triggers or routines, usually because root had made it and the user of the site may not. The message has the name of a file with all of them, and a command that loads it as the user of the database, for example `sudo cat /var/lib/simple-panel/backup/kept/shop-20261223-100000.sql | mariadb --sandbox --binary-mode --skip-local-infile --force --user=shop --password shop`. It asks for the password of that user, which is in the configuration of the site, and creates everything that he may create. **Never load this file as root of MariaDB**, also not with `sudo mariadb`: the site has written what is in it, and somebody who has broken into the site can hide statements there that would then run with all rights. Read the file, and create by hand what root had made. Then apply the settings of the site again in the panel.
- **"Something still holds a lock on the database ..."**: a transaction that was prepared (`XA PREPARE`) and left keeps its locks without any connection, and a restore or a deletion waits for it in vain. Usual applications do not use them, so it may be the work of somebody who has broken into the site. The message says how many there are and has the finished command that ends them; MariaDB does not say which site they belong to. Use only that command. **Do not paste an ID that `XA RECOVER` prints into a shell**: the site has chosen it, and it can hold a command.
- **"PostgreSQL refuses something in the dump"**: the backup has something that the user of the database may not make, for example an extension that only the user `postgres` can add, or it is damaged. The site is as it was before. What PostgreSQL has said is in the log of the restore, `sudo journalctl -u 'simple-panel-restore*'`, or in the output of the command if you have started it on the server. Another backup may do, or load the database [by hand](recovery.md#reading-a-backup-without-the-panel).
- **A site stays off after a restore was cut off**: its tables are not back yet, most likely because MariaDB does not run. Until then its PHP, cron jobs and programs do not run, because its files would work on the tables of another time. nginx goes on serving its static files, pages of PHP show an error, and the panel says why. Start MariaDB with `sudo systemctl start mariadb`; the rest happens by itself within a minute. If you want to delete such a site instead, `sudo simple-panel site delete DOMAIN --without-backup` first tells you where its tables are and how to copy them.
- **"A place did not answer, so a newer backup may be there"**: the restore goes on with what it has found. If you want the newer one, stop, solve the problem and run the command again.
- **"This backup has settings that this version of the panel does not have"**: a newer version made it. Update the panel first. Otherwise the site could come back without something that restricts who may visit it.
- The details are in the journal: `sudo journalctl -u 'simple-panel-backup*' -u 'simple-panel-restore*'`.

### The disk is full

The panel needs a little room as well, to let somebody sign in and to begin a job. It keeps 8 MB for that, which it frees when nothing can be stored any more: then try once more, and disable or delete the site that fills the disk. If that room is used up too, pages of somebody who is signed in can still be read for up to an hour, but nobody can sign in, and after a restart the panel only shows a page that says so. Everything here works over SSH, also then. The panel starts by itself once there is room.

1. Delete older backups on the server. This works on a disk that is full. It says how many go and asks, then removes them and says how much room that has made. The newest backup of every site that is on the server stays. Because of `--once`, nothing goes in the remote place, and the next backups are kept for as long as before:

   ```sh
   sudo simple-panel backup retention --days 7 --once
   ```

   The weekly and monthly backups stay. `sudo simple-panel backup retention --days 7 --weeks 0 --months 0 --once` deletes those on the server as well, for good.

2. If that is not enough, see what needs the space. Delete large files that nobody needs, or whole sites:

   ```sh
   sudo du -xh --max-depth=1 /var/www /var/backups /var/log /var/lib/mysql /var/lib | sort -h | tail -n 20
   sudo simple-panel site delete old.example.com --without-backup
   ```

   The second command asks for the name of the site, and makes no last backup, which would need space again. The earlier backups of the site stay. To delete single files of a site, log in as that site over SFTP or SSH. A site gives its files any name, also one that has a command in it, so do not paste such names into a shell of root.

3. Once there is room, make a new backup:

   ```sh
   sudo simple-panel backup run
   ```

If the disk stays that full, the server needs a larger one.
