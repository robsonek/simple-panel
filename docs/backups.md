# Backups

simple-panel backs up every site once a day from the start. This page says what is in a backup, how to keep backups outside of the server, and how to get your sites back. **If something is lost right now, go to [Recovery](#recovery).**

Two things are worth doing right after the setup:

1. Keep the **recovery key** somewhere else than on the server, for example in your password manager. The setup shows it at its end. Nobody can read a backup without it, not even you.
2. Add a **remote place** with `sudo simple-panel backup setup`. Backups on the server itself help against mistakes, but not against a broken disk or somebody who takes the server over.

## What is in a backup

A backup is made for each site by itself, so you can restore one site without touching the others. It has:

- all files in `/var/www/DOMAIN`, including hidden ones and links;
- each database of the site with its tables, views, triggers, routines and events, as it was at one moment;
- the settings of the site: domain, aliases, whether visitors are sent to the main domain, PHP version and limits, the target of a proxy and whether its certificate is checked, redirects, passwords for visitors (as hashes), blocked addresses, whether only Cloudflare may connect, HTTP/3, the names of the extensions that were added to its PHP version, cron jobs and SSH keys;
- the certificate that you have uploaded or that Let's Encrypt has issued, with its key;
- the hashes of the database passwords, so that the password in the configuration of your application still works after a restore.

With every backup of everything, the panel saves itself as well: its database, `/etc/simple-panel` and your own nginx directives in `/etc/nginx/simple-panel.d`. These are there for you to look things up. No command puts them back, see [Reading a backup without the panel](#reading-a-backup-without-the-panel).

## What is not in a backup

- The directory `.sp` in a site, which belongs to the panel: PHP sessions, unfinished uploads and the output of cron jobs. After a restore, visitors have to log in again.
- Logs.
- Accounts of the panel and rules of the firewall are not restored. On a new server, you create your account and open your ports again.
- SSH keys that you have written into the file of a site by hand and that the panel cannot store, for example with options such as `from=`. The SSH tab of the site shows them.
- Files that nobody could open, because their paths have more than 4096 characters. The panel says how many there were.
- Views that use something which does not exist any more, and the history of system-versioned tables.
- Extended attributes and access control lists. Everything belongs to the user of the site after a restore. A file that had two names (a hard link) becomes two files, and a file with holes needs its whole size on the disk.

What changes while a backup runs is in it as it was when its turn came. The files and the database of a site are therefore from slightly different moments.

## Where backups are, and for how long

| | On the server | Remote |
|---|---|---|
| Place | `/var/backups/simple-panel` | S3 or SFTP, added by you |
| Set up | by the setup | `sudo simple-panel backup setup` |
| How often | every day at about 2 o'clock; the panel offers every 1, 6, 12 or 24 hours | together with the local one |
| Kept for | 14 days | 14 days, unless you chose `--append-only` |

If one place fails, the other one goes on, and the page **Backups** in the panel shows the state of both. It warns when there is no remote place, when the last complete backup is older than 48 hours and when the weekly check finds damage.

All places are used one after the other: first every site is saved on the server, then every site in the remote place. So no site waits for the upload of another one before it is saved on the server. But a new run begins only when the last one has ended: while a remote backup runs, no new local one starts. A slow upload to the remote place therefore delays the next backup of every site, also the one on the server: if your uploads take hours, there are fewer local backups than you have chosen.

What stays, for each site by itself:

- everything from the 14 days before its newest backup, and
- the newest backup of each of the last 14 days that have one.

So if the backups of a site stop working, or if the whole server is lost, the old ones stay, however old they get. When they start again after a long pause, or on a new server, the first new one does not push the old ones out: each day with a new backup takes the place of one old day. Within about two weeks you have to notice that something was wrong with the new ones. A backup that a restore has made of the state before it counts for a day only if that day has no other.

To keep backups for another time, at least 3 days, run `sudo simple-panel backup retention --days 30`. That also removes at once from the server what is too old then, and with the next backup of everything from the remote place. The newest backup of every site stays in any case.

Only for a site that was deleted in the panel or with `simple-panel site delete`, all backups go in the end: once the last one, which was made for the deletion, is older than 14 days. Until then the rules above hold for it as well. If that last backup did not reach the remote place, for example because it was down, the older ones stay there until you remove them, see [below](#removing-backups-by-hand). The same is true everywhere if you delete a site with `--without-backup`, and then `backup restore --all` on a new server also brings the site back.

Nothing expires while the clock of the server is not synchronized, or if there are backups from the future: with a wrong clock, a good backup looks old. The page **Backups** says so.

Backups on the server leave 5 % of its disk free (at least 1 GB and at most 10 GB). When one would need more, it stops with an error, removes what it has written so far and leaves the earlier backups alone. Remote backups go on until a fifth of that is left, because only the dumps of the databases need room on the server, and only for a moment.

The panel can start backups, change how often they run and restore one of a site that exists. It cannot delete a backup, shorten how long they are kept or turn them off. Only root can do that on the server. Within an hour, it can start at most 4 backups and 20 restores; there is no such limit on the server. So somebody who gets into the panel, but not onto the server, cannot destroy your backups at once. But he can delete a site or ruin it, and then its backups expire as described above. That is the time you have to notice it: 14 days, or what you have set, and never less than 3.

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

In both cases, nothing is deleted at the previous place, and nothing expires there any more. Keep the recovery key as long as you may need those backups, and delete them there yourself once you do not. The command says which key that is and what else is left to do, such as deleting the access key at your provider. To come back to the place, run the setup again. A script has to give `--yes`.

## If somebody takes the server over

Whoever is root on your server has the keys to the remote place too. Then only the storage itself can protect the backups. Do one of these, best together:

**Versioning with object lock (recommended, S3 only).** Turn on versioning for the bucket, and object lock with a default retention of, for example, 30 days. A deleted or overwritten object then stays as an older version, which nobody can remove before its time, not even with your access key. The panel works as usual. Add a lifecycle rule that deletes non-current versions after the same time, or the bucket grows for ever. To use the backups after an attack, copy the bucket as it was before that into a new one, for example with `rclone copy --s3-version-at "2026-12-20" ...`, and recover from there.

**An append-only key (S3).** Give the server a key that cannot delete backups, and run the setup with `--append-only`. The server then never deletes anything there, and that stays so until you run the setup with `--append-only=false`, or connect the place to another server, which has to be told again. The key needs `s3:ListBucket` and `s3:GetBucketLocation` for the bucket, `s3:GetObject` and `s3:PutObject` for everything in the directory, and `s3:DeleteObject` only for `locks/*` in it. `s3:PutObject` can still overwrite objects, so versioning is needed here as well. Nothing expires by itself then. Remove old backups from time to time from your own computer with a key that may do that. First look for backups in which files are missing:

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

Leave out neither of the two: with `--keep-within` alone, the first new backup after a pause of two weeks would take all earlier ones away. While you do any of this, no backup may run on the server, because its restic and yours could get into each other's way. Run `sudo systemctl stop simple-panel-backup.timer` there before, look that the page **Backups** shows no running backup, and run `sudo systemctl start simple-panel-backup.timer` afterwards.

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

In the panel, open the site, then **Backups**. Choose a backup and whether you want the files, the databases or both. The panel first makes a backup of the present state, so you can go back. The site works while the backup is fetched and is off only for a moment at the end. If anything fails, the site stays as it was.

**What changes in the site after that backup has begun, until the site is stopped at the end, is lost**, as far as it is in what you restore: new orders, registrations and uploads are neither in the backup of the present state nor in the restored site. With a large site or a slow line, that can be an hour. If that matters, disable the site under **Settings** before you restore it, and enable it again afterwards. Its visitors then get an error, and its PHP and cron jobs stop, so nothing changes any more. Only an open SSH session, an SSH key or a program that you run outside of the panel still can.

The tab also shows how the last restore of the site went. That matters if the panel or its agent is restarted meanwhile: a restore that has begun goes on by itself, although its job has ended. One that was still waiting for a backup of the site to end does not begin any more, so start it again.

If you restore the databases, all tables in them are those of the backup. A database that was deleted since then comes back, and one that is not in the backup stays as it is.

If you restore only the files, the databases keep their content but get the passwords of that time again, because the configuration in the files has those. Settings, cron jobs and SSH keys stay as they are. What somebody has changed by hand in the files that the panel writes for a site, such as its virtual host, stays as well if you restore only the files or only the databases. So does a deleted table of the cron jobs, while other files that are gone are written again. A restore of both writes all of these files again, as if you applied the site.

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

The panel makes a last backup before it deletes a site, and does not delete it if that fails. What the site writes after that backup has begun, until the site is stopped, may not be in it; with a large site and a slow line, that can be an hour. A deletion that has begun goes on by itself, also if the panel is restarted meanwhile and its job was cut off: the page of the site says so. Until that backup expires, this brings the site back with its settings, databases, cron jobs and SSH keys:

```sh
sudo simple-panel backup restore --site shop.example.com
```

If there are older backups, the command names the last one before the deletion, in case the site was empty or broken when it was deleted. `sudo simple-panel backup list --site shop.example.com` shows all, and `--snapshot` with its ID restores another one.

It shows up in the panel by itself when you open the **Dashboard** or **Sites**. To delete a site without a last backup, run `sudo simple-panel site delete shop.example.com --without-backup`. It asks for the name of the site; a script has to give `--yes`. The panel goes on listing a site that was deleted with this command, as "Not on the server": its page has the command that brings it back, deletes it there as well, or creates it anew and empty once you confirm that with a code.

## Recovery

Stay calm: a restore deletes no backup, and you can repeat every command here. Which of these do you have?

- **[Only the remote storage and the recovery key](#only-the-remote-storage)** — the server is gone.
- **[Only the old disk, or a copy of `/var/backups/simple-panel`](#only-the-old-disk)** — the server is gone, and there was no remote place.
- **[The server still runs, but one site is broken](#one-site-is-broken)**

### Only the remote storage

You need the recovery key of the lost server, and the data of your storage: for S3 the endpoint, bucket, directory and keys; for SFTP the account.

1. If the old server may still run, turn it off. Two servers must never use the same place.

2. Get a clean server with Debian 13 and enough space for all sites, and install the panel as you did the first time. It shows a new recovery key, which is only for the backups on the new server.

3. Connect the storage, with the same place as on the lost server:

   ```sh
   sudo simple-panel backup setup
   ```

   - It asks for the recovery key: enter that of the **lost** server. Capitals, spaces and dashes do not matter.
   - It asks whether to create a new repository: **stop with Ctrl-C.** The place is mistyped, because there are no backups. Run the command again with the right one.
   - It says that a server has left a lock there: the old one was lost during a backup. Look whether that is the name of the old server, and enter `yes`.
   - For SFTP, it shows a new public key. Add it on the other side.

   At the end, it lists the sites that it has found, with the time of their last backups.

   The new server deletes none of these backups until you say for how long to keep them, see [After a recovery](#after-a-recovery). If the lost server was not to delete anything there, run the setup above once more with `--append-only`.

4. Bring all sites back:

   ```sh
   sudo simple-panel backup restore --all
   ```

   If one site fails, the others go on. The last lines say which and why. Solve that and run the command again.

5. Go on with [After a recovery](#after-a-recovery).

### Only the old disk

You need the directory `/var/backups/simple-panel` of the old server, and its recovery key. If you have the whole disk, the key is on it.

1. Get a clean server with Debian 13 and enough space for the backups and all sites, and install the panel as you did the first time.

2. Mount the old disk there, or copy the directory from it, so that the backups are in `/mnt/var/backups/simple-panel`. Then put them in the place of the new, empty ones:

   ```sh
   sudo systemctl stop simple-panel-backup.timer
   sudo mv -T /var/backups/simple-panel /var/backups/simple-panel.new
   sudo cp -aT /mnt/var/backups/simple-panel /var/backups/simple-panel
   sudo chown -R root:root /var/backups/simple-panel
   ```

   If the copy is cut off, run it and the last command again. Do not move anything a second time.

3. The backups need their old recovery key. If you have the whole disk, copy it:

   ```sh
   sudo cp /mnt/etc/simple-panel/backup/local.key /etc/simple-panel/backup/local.key
   ```

   Otherwise type it into that file, in place of the one that is there. Capitals, spaces and dashes do not matter:

   ```sh
   sudo nano /etc/simple-panel/backup/local.key
   ```

4. Let the setup check both. It says if the key does not fit, and turns the backups on again:

   ```sh
   sudo simple-panel setup
   ```

   It deletes none of the old backups until you say for how long to keep them, see [After a recovery](#after-a-recovery).

5. Bring all sites back:

   ```sh
   sudo simple-panel backup restore --all --from local
   ```

6. Once the sites work, remove what you have moved away, and add a remote place:

   ```sh
   sudo rm -r /var/backups/simple-panel.new
   sudo simple-panel backup setup
   ```

7. Go on with [After a recovery](#after-a-recovery).

### One site is broken

In the panel, open the site, then **Backups**, and restore one from before the damage. If the panel does not work, do the same on the server. Look at the times first, because the newest backup may already have the damage:

```sh
sudo simple-panel backup list --site shop.example.com
sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd
```

If the whole directory of a site in `/var/www` is gone, neither works, and the message says what to do. First make sure that the disk with it is mounted (`findmnt`). If the files are really lost, make an empty directory, apply the site in the panel (**Overview**), and then restore it:

```sh
sudo mkdir /var/www/shop.example.com
```

The present state is saved first, so you can go back. If that fails because the disk is full, and the present state can go, add `--no-safety-backup`. If the site was deleted, the second command brings it back with everything.

### After a recovery

1. Open **Sites** in the panel. All of them are there. To look at a site before you change the DNS, add it to the `hosts` file of your computer with the address of the new server.

2. Point the DNS of the domains to the new server. The certificates from the backup work until they expire. The panel orders new ones by itself as soon as the domains lead there.

3. Open your own ports under **Firewall** again. If you had nginx directives of your own in `/etc/nginx/simple-panel.d`, take them from a backup of the panel itself, see [below](#reading-a-backup-without-the-panel). Choose one of the lost server by its date: the newest one may be from the new server, which does not have them.

4. **Keep the old recovery key.** The place that you have connected goes on with it, for good. If you came from the remote storage, you have two keys now: the old one for the remote place and the new one for the backups on the server.

5. Look at each site soon.

6. Once all sites are back and work, say for how long backups are to be kept. The new server does not know the number of the lost one, and until then it deletes nothing in the place with the old backups. **Older ones are then deleted for good**, on the server at once and in the remote place with the next backup, and later each day with a new one takes the place of one old day, see [above](#where-backups-are-and-for-how-long). So take a large number if you are not sure; you can lower it at any time. If you have the whole old disk, the number of the lost server is in `/mnt/etc/simple-panel/backup/retention`; there is no such file if it was 14.

   ```sh
   sudo simple-panel backup retention --days 60
   ```

### Good to know

- A restore creates each site with its user, PHP version (which is installed if it is missing), certificate, files, databases, cron jobs and SSH keys. If no other site uses that version yet, the extensions of the page **PHP** that it had are added as well. Otherwise, and for extensions that were installed on the server, the command names those that are missing.
- Sites that you had deleted on purpose are left out, as far as their last backup is in this place. If it was only on the lost server, or if you had deleted the site with `--without-backup`, it comes back, and you can delete it again. For a single site, use `--site DOMAIN` instead of `--all`.
- It is safe to wait: the backups of a site that is not restored yet stay. Only those that are older than the number of days before its last backup go, and those of a site that had been deleted, once you have said for how long to keep backups. But do not create a site by hand first and leave it like that: the panel then makes backups of the empty site, and after about two weeks these have taken the place of the real ones. The panel asks before it creates a site of which there are backups.
- **If you have created a site by hand already**, delete it and restore the real one from an older backup, because the newest ones are those of the empty site: `sudo simple-panel backup list --site DOMAIN` shows all with their dates and sizes, and `sudo simple-panel backup restore --site DOMAIN --snapshot ID` brings one back, with its settings, cron jobs and SSH keys. Do not wait with that. If the empty site was deleted in the panel, that has made a last backup of it, and 14 days later all backups of that name go, also those of the lost server. `backup restore --all` does not bring back the real one either: it leaves out a site that was deleted, or takes the newest backup.
- The new server also needs an SSH server that is fit for sites, as after the setup. Otherwise the keys of a site are stored, but nobody can log in to it with them until that is solved, and the message says what to do.
- A site that is a proxy to a name, and not to an address, needs a name server that nginx can use on the new server. Without one, it is not restored, and the message says what to do.
- If the PHP version of an old backup cannot be installed any more, the site cannot be restored as it was. Create it by hand with a newer version, and take the files and databases from the backup, see below. Settings, cron jobs and SSH keys have to be entered again; `site.json` in the backup has them.

## Reading a backup without the panel

The repositories are ordinary [restic](https://restic.net) repositories. With restic and the recovery key you can read them on any computer:

```sh
export RESTIC_PASSWORD='ABCDE-FGHIJ-...'
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY snapshots
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY restore latest --host shop.example.com --target /tmp/shop
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY snapshots --host simple-panel
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY restore ID --target /tmp/panel
```

Type the key exactly as the setup has shown it, in capitals and with the dashes. For SFTP, the place is `sftp:USER@HOST:DIRECTORY`:

```sh
restic -r sftp:USER@HOST:DIRECTORY snapshots
```

The host of a snapshot is the domain of the site, or `simple-panel` for the panel itself. A site has `/files`, `/databases/NAME.sql` and `/site.json`; the panel has `/panel`, `/config` and `/nginx`. `site.json` and `/config` have private keys, so take care where you put them.

A snapshot in which files are missing because they could not be read is marked by another one, with the host `simple-panel-incomplete` and the ID of the bad one in its tag. The panel never uses such a snapshot. If you restore by hand, look at the tags first.

The files `/databases/NAME.sql` have what a site has written. **Load one only as the user of its own database and never as root of MariaDB**: somebody who has broken into the site can hide statements in it that would then run with all rights. This is how the panel would do it by hand:

```sh
sudo cat /tmp/shop/databases/shop.sql | mariadb --sandbox --binary-mode --skip-local-infile --user=shop --password shop
```

As long as the server works, you can look the key up there: `sudo cat /etc/simple-panel/backup/local.key` for the backups on the server and `/etc/simple-panel/backup/remote.key` for the remote ones. They differ only on a server that has taken over an older repository.

### Removing backups by hand

The panel has no command for this. To remove all backups of a site that is not on the server any more, for example from the storage on the server:

```sh
sudo flock /run/simple-panel-backup-local.lock env RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel forget --host old.example.com --unsafe-allow-remove-all --prune
```

`flock` keeps the backups of the panel away meanwhile. Always use it when you change something in this directory. For the remote place, the file is `/run/simple-panel-backup-remote.lock`.

## When something goes wrong

- **"The disk with ... has only ... free"**: no earlier backup was removed, and remote backups go on for a while. See [The disk is full](#the-disk-is-full).
- **"No answer within 1m"**: the remote place cannot be reached or refuses the keys. The rest of the message says which. Run `sudo simple-panel backup setup` again to change them.
- **"... is locked by others"**: a program that uses the place has left a lock there, most likely because it was killed. The panel removes its own locks by itself, but not those of others, because they may be at work. The message has the name of the other server and says when it was there last. If that server is gone, run `sudo simple-panel backup unlock`. The same command removes a lock that is damaged. If it still runs, it must not use this place: turn its backups off first. With restic by hand, `restic unlock` does the same.
- **"The backup got no further for 30 minutes" or "was not done after 6 hours"**: the backup of this site was given up, so that the others have their turn, and it comes last next time. Something in the files of the site may keep restic waiting, such as a named pipe that is put in the place of a file, or there are files with holes of many terabytes; `sudo find /var/www/DOMAIN -type p` and `sudo find /var/www/DOMAIN -size +100G` find them. Delete them over SFTP or SSH as the site, and do not paste their names into a shell of root: the site has chosen them. If the site is that large or your line is that slow, allow more time with `sudo simple-panel backup limit --hours 24`. The price is that no other backup starts as long as this one runs, also on the server. So for a large first upload, set the limit back afterwards: `sudo simple-panel backup limit --hours 6`.
- **"The clock of this server is not synchronized"** or **"have a time in the future"**: new backups are made, but none expires, so the disk fills slowly. See what `timedatectl` says. If the clock is right and only some backups have a wrong time, the message has the command that tells the panel so.
- **"A backup, a restore or another setup is running on this server"**: `sudo simple-panel backup setup` changes the remote place only while nothing uses it. Run it again once that has ended; the page **Backups** shows it.
- **"There is another one now than the one that was set up"**: somebody has put other backups in the place of those that the panel knows, for example from an old disk. The message has the command that makes the panel use them.
- **"A restore of ... needs the database ..."**: a restore keeps the names of its databases and of their users for itself until it has ended. Wait for that, or choose another name.
- **One site fails, the others do not**: the page **Backups** names it with the reason. Its earlier backups stay.
- **"MariaDB does not have the database ... any more"**: the site itself has deleted it, which its database user may do. New backups have everything else. The last one that has the database stays until you decide: restore the databases of the site from it, or delete the database in the panel if it can go.
- **A timer that is off, or a repository that is gone**: `sudo simple-panel setup` can run at any time. It starts the backups again unless you have turned them off, makes a new repository if there is none, and says so.
- **A check has failed**: something in the repository is damaged. Move the directory `/var/backups/simple-panel` away and run `sudo simple-panel setup`, or use another directory for the remote place, so that new backups are good. Keep the old repository: most of it can still be read.
- **A restore was cut off**, for example because the server was restarted: the panel puts the site back as it was within a minute after the start.
- **"... could not all be created again"** after a restore that failed: the tables and files are as before, but MariaDB has refused one of the views, triggers or routines, usually because root had made it and the user of the site may not. The message has the name of a file with all of them, and a command that loads it as the user of the database, for example `sudo cat /var/lib/simple-panel/backup/kept/shop-20261223-100000.sql | mariadb --sandbox --binary-mode --skip-local-infile --force --user=shop --password shop`. It asks for the password of that user, which is in the configuration of the site, and creates everything that he may create. **Never load this file as root of MariaDB**, also not with `sudo mariadb`: the site has written what is in it, and somebody who has broken into the site can hide statements there that would then run with all rights. Read the file, and create by hand what root had made. Then apply the site again in the panel.
- **"Something still holds a lock on the database ..."**: a transaction that was prepared (`XA PREPARE`) and left keeps its locks without any connection, and a restore or a deletion waits for it in vain. Usual applications do not use them, so it may be the work of somebody who has broken into the site. The message says how many there are and has the finished command that ends them; MariaDB does not say which site they belong to. Use only that command. **Do not paste an ID that `XA RECOVER` prints into a shell**: the site has chosen it, and it can hold a command.
- **A site stays off after a restore was cut off**: its tables are not back yet, most likely because MariaDB does not run. Until then its PHP and cron jobs do not run, because its files would work on the tables of another time. nginx goes on serving its static files, pages of PHP show an error, and the panel says why. Start MariaDB with `sudo systemctl start mariadb`; the rest happens by itself within a minute. If you want to delete such a site instead, `sudo simple-panel site delete DOMAIN --without-backup` first tells you in which database its tables are and how to copy them.
- **"A place did not answer, so a newer backup may be there"**: the restore goes on with what it has found. If you want the newer one, stop, solve the problem and run the command again.
- **"This backup has settings that this version of the panel does not have"**: a newer version made it. Update the panel first. Otherwise the site could come back without something that restricts who may visit it.
- The details are in the journal: `sudo journalctl -u 'simple-panel-backup*' -u 'simple-panel-restore*'`.

### The disk is full

The panel needs a little room as well, to let somebody sign in and to begin a job. It keeps 8 MB for that, which it frees when nothing can be stored any more: then try once more, and disable or delete the site that fills the disk. If that room is used up too, pages of somebody who is signed in can still be read for up to an hour, but nobody can sign in, and after a restart the panel only shows a page that says so. Everything here works over SSH, also then. The panel starts by itself once there is room.

1. Keep backups for a shorter time. This works on a disk that is full, removes the older ones at once and says how much room that has made. The newest backup of every site stays. If this server has taken over the backups of a lost one, the number counts for those too, so take one that is large enough for them:

   ```sh
   sudo simple-panel backup retention --days 7
   ```

2. If that is not enough, see what needs the space. Delete large files that nobody needs, or whole sites:

   ```sh
   sudo du -xh --max-depth=1 /var/www /var/backups /var/log /var/lib/mysql /var/lib | sort -h | tail -n 20
   sudo simple-panel site delete old.example.com --without-backup
   ```

   The second command asks for the name of the site, and makes no last backup, which would need space again. The earlier backups of the site stay. To delete single files of a site, log in as that site over SFTP or SSH. A site gives its files any name, also one that has a command in it, so do not paste such names into a shell of root.

3. Once there is room, set the days back **first**, and then make a new backup. The number counts for the remote place as well: a backup that runs while it is 7 deletes the older ones there too, today or in the coming night. The first command has said what the number was before; it is 14 if you have never changed it.

   ```sh
   sudo simple-panel backup retention --days 14
   sudo simple-panel backup run
   ```

If the disk stays that full, the server needs a larger one.

## What has been tried

The recovery on a new server is an automatic test (`TestDisasterRecovery`): one virtual machine is set up, backed up to S3 and deleted; the backups are made to look 60 days old; a second one gets only the data of the S3 server and the recovery key and follows the steps above, except for the DNS, with two scheduled backups before the restore, and the old server is lost in the middle of a prune, so its lock is still there. Another test does the same with nothing but a copy of `/var/backups/simple-panel`, and one brings back a server whose disk is nearly full. These tests take the commands from this page. The tests also restore over SFTP, delete a site and bring it back, fill the disk, break the storage, kill a restore at several points and restart the agent during one.

The S3 server of the tests is [versitygw](https://github.com/versity/versitygw), and the SFTP server is OpenSSH. No commercial provider was tried, and neither were object lock, versioning and the append-only key.
