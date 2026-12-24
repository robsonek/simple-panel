# Backups

simple-panel backs up every site once a day from the start. This page says what is in a backup, how to keep backups outside of the server, and how to get your sites back, also after the server is gone.

Two things are worth doing right after the setup:

1. Keep the **recovery key** somewhere else than on the server, for example in your password manager. The setup shows it at its end. Nobody can read a backup without it, not even you.
2. Add a **remote place** with `sudo simple-panel backup setup`. Backups on the server itself help against mistakes, but not against a broken disk or somebody who takes the server over.

## What is in a backup

A backup is made for each site by itself, so you can restore one site without touching the others. It has:

- all files in `/var/www/DOMAIN`, including hidden ones and links;
- each database of the site with its tables, views, triggers, routines and events, as it was at one moment;
- the settings of the site: domain, aliases, whether visitors are sent to the main domain, PHP version and limits, the target of a proxy and whether its certificate is checked, redirects, passwords for visitors (as hashes), blocked addresses, whether only Cloudflare may connect, HTTP/3, cron jobs and SSH keys;
- the certificate that you have uploaded or that Let's Encrypt has issued, with its key;
- the hashes of the database passwords, so that the password in the configuration of your application still works after a restore.

With every backup of everything, the panel saves itself as well: its database, `/etc/simple-panel` and your own nginx directives in `/etc/nginx/simple-panel.d`. These are there for you to look things up. No command puts them back, see [Reading a backup without the panel](#reading-a-backup-without-the-panel).

## What is not in a backup

- The directory `.sp` in a site, which belongs to the panel: PHP sessions, unfinished uploads and the output of cron jobs. After a restore, visitors have to log in again.
- Logs.
- Accounts of the panel and rules of the firewall are not restored. On a new server, you create your account and open your ports again.
- Files that nobody could open, because their paths have more than 4096 characters. The panel says how many there were.
- Views that use something which does not exist any more, and the history of system-versioned tables.
- Extended attributes and access control lists. Everything belongs to the user of the site after a restore. A file that had two names (a hard link) becomes two files.

What changes while a backup runs is in it as it was when its turn came. The files and the database of a site are therefore from slightly different moments.

## Where backups are, and for how long

| | On the server | Remote |
|---|---|---|
| Place | `/var/backups/simple-panel` | S3 or SFTP, added by you |
| Set up | by the setup | `sudo simple-panel backup setup` |
| How often | every day at about 2 o'clock; the panel offers every 1, 6, 12 or 24 hours | together with the local one |
| Kept for | 14 days | 14 days, unless you chose `--append-only` |

If one place fails, the other one goes on, and the page **Backups** in the panel shows the state of both. It warns when there is no remote place, when the last complete backup is older than 48 hours and when the weekly check finds damage.

To keep backups for another time, at least 3 days, run `sudo simple-panel backup retention --days 30`. The days count from the newest backup of a site. So if its backups stop working, or if the whole server is lost, the old ones stay, however old they get. Only for a site that was deleted in the panel or with `simple-panel site delete`, they count from the day of its last backup, and then all of them go. If that last backup did not reach the remote place, for example because it was down, the older ones stay there until you remove them, see [below](#removing-backups-by-hand).

Backups leave 5 % of the disk free (at least 1 GB and at most 10 GB). When a backup would need more, it stops with an error, removes what it has written so far and leaves the earlier backups alone.

The panel can start backups, change how often they run and restore one of a site that exists. It cannot delete a backup, shorten how long they are kept or turn them off. Only root can do that on the server. So somebody who gets into the panel, but not onto the server, cannot destroy your backups.

## A remote place on S3

Any provider with an S3 interface works. You need a bucket, which must exist, and an access key that may read, write and delete in it. Use a bucket or at least a directory (prefix) of its own for each server: two servers must never share one.

```sh
sudo simple-panel backup setup
```

The command asks for the endpoint, the bucket, the directory and the keys, tests them and creates the repository. It has the same recovery key as the backups on the server. Then make the first backup, which takes the longest, and look at the result:

```sh
sudo simple-panel backup run
sudo simple-panel backup list
```

To set it up from a script, use flags. Keys are never given as arguments, because every user of a server can see those, but in a file with the access key on the first line and the secret key on the second:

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

## If somebody takes the server over

Whoever is root on your server has the keys to the remote place too. Then only the storage itself can protect the backups. Do one of these, best together:

**Versioning with object lock (recommended, S3 only).** Turn on versioning for the bucket, and object lock with a default retention of, for example, 30 days. A deleted or overwritten object then stays as an older version, which nobody can remove before its time, not even with your access key. The panel works as usual. Add a lifecycle rule that deletes non-current versions after the same time, or the bucket grows for ever. To use the backups after an attack, copy the bucket as it was before that into a new one, for example with `rclone copy --s3-version-at "2026-12-20" ...`, and recover from there.

**An append-only key (S3).** Give the server a key that cannot delete backups, and run the setup with `--append-only`. The server then never deletes anything there, and that stays so until you run the setup with `--append-only=false`. The key needs `s3:ListBucket` and `s3:GetBucketLocation` for the bucket, `s3:GetObject` and `s3:PutObject` for everything in the directory, and `s3:DeleteObject` only for `locks/*` in it. `s3:PutObject` can still overwrite objects, so versioning is needed here as well. Nothing expires by itself then. Remove old backups from time to time from your own computer with a key that may do that. First look for backups in which files are missing:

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
restic -r s3:https://ENDPOINT/BUCKET/DIRECTORY forget --group-by host --keep-within 14d --prune
```

**SFTP** has no such protection of its own: who can write can also delete. Use a storage that makes snapshots which cannot be deleted with this account, or another server that copies the directory away regularly.

In any case, keep the recovery key and the login of your storage provider away from the server.

## Restoring a site

In the panel, open the site, then **Backups**. Choose a backup and whether you want the files, the databases or both. The panel first makes a backup of the present state, so you can go back. The site works while the backup is fetched and is off only for a moment at the end. If anything fails, the site stays as it was.

The tab also shows how the last restore of the site went. That matters if the panel or its agent is restarted meanwhile: a restore that has begun goes on by itself, although its job has ended. One that was still waiting for a backup of the site to end does not begin any more, so start it again.

If you restore the databases, all tables in them are those of the backup. A database that was deleted since then comes back, and one that is not in the backup stays as it is.

If you restore only the files, the databases keep their content but get the passwords of that time again, because the configuration in the files has those. Settings, cron jobs and SSH keys stay as they are.

The same on the server:

```sh
sudo simple-panel backup list --site shop.example.com
sudo simple-panel backup restore --site shop.example.com                             # the newest one
sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd --files # only the files of an older one
```

`--no-safety-backup` leaves out the backup of the present state, for example because the disk is full.

### A site that was deleted

The panel makes a last backup before it deletes a site, and does not delete it if that fails. Until that backup expires, this brings the site back with its settings, databases, cron jobs and SSH keys:

```sh
sudo simple-panel backup restore --site shop.example.com
```

It shows up in the panel by itself when you open **Sites**. To delete a site without a last backup, run `sudo simple-panel site delete shop.example.com --without-backup`.

## Recovery on a new server

You need the recovery key of the lost server, and the data of your storage: for S3 the endpoint, bucket, directory and keys; for SFTP the account.

1. Get a clean server with Debian 13 and enough space for all sites, and install the panel there as you did the first time. The setup shows a new recovery key. That one is for the backups on the new server; you will not need it below.

2. Connect the storage:

   ```sh
   sudo simple-panel backup setup
   ```

   Enter the same place as on the lost server. The command finds the old backups and asks for **their** recovery key. Capitals, spaces and dashes do not matter. For SFTP, the new server has another public key, which you have to add on the other side.

   At the end, it lists the sites that it has found, with the time of their last backups.

3. Bring all sites back:

   ```sh
   sudo simple-panel backup restore --all
   ```

   This creates each site with its user, PHP version (which is installed if it is missing), certificate, files, databases, cron jobs and SSH keys. Sites that you had deleted on purpose are left out, as far as their last backup is in this storage: if it was only on the lost server, such a site comes back, and you can delete it again. If one site fails, the others go on, and you can repeat the command. It is also safe to wait: backups of the lost server that are not restored yet do not expire. For a single site use `--site DOMAIN` instead of `--all`.

   The new server also needs an SSH server that is fit for sites, as after the setup. Otherwise the keys of a site are stored, but nobody can log in to it with them until that is solved, and the message says what to do.

   A site that is a proxy to a name, and not to an address, needs a name server that nginx can use on the new server. Without one, it is not restored, and the message says what to do.

4. Open **Sites** in the panel. All of them are there. To look at a site before you change the DNS, add it to the `hosts` file of your computer with the address of the new server.

5. Point the DNS of the domains to the new server. The certificates from the backup work until they expire. The panel orders new ones by itself as soon as the domains lead there.

6. Open your own ports under **Firewall** again. If you had nginx directives of your own in `/etc/nginx/simple-panel.d`, take them from a backup of the panel itself, see below. Choose one of the lost server by its date: the newest one may be from the new server, which does not have them.

The new server goes on with the same remote repository, so the old server must not use it any more. If it still runs, turn it off first or run `sudo systemctl disable --now simple-panel-backup.timer` on it.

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

The host of a snapshot is the domain of the site, or `simple-panel` for the panel itself. A site has `/files`, `/databases/NAME.sql` and `/site.json`; the panel has `/panel`, `/config` and `/nginx`. `site.json` and `/config` have private keys, so take care where you put them.

A snapshot in which files are missing because they could not be read is marked by another one, with the host `simple-panel-incomplete` and the ID of the bad one in its tag. The panel never uses such a snapshot. If you restore by hand, look at the tags first.

As long as the server works, you can look the key up there: `sudo cat /etc/simple-panel/backup/local.key` for the backups on the server and `/etc/simple-panel/backup/remote.key` for the remote ones. They differ only on a server that has taken over an older repository.

### Removing backups by hand

The panel has no command for this. To remove all backups of a site that is not on the server any more, for example from the storage on the server:

```sh
sudo RESTIC_PASSWORD_FILE=/etc/simple-panel/backup/local.key restic -r /var/backups/simple-panel forget --host old.example.com --unsafe-allow-remove-all --prune
```

## When something goes wrong

- **"The disk has only ... free"**: make room or use a larger disk. No earlier backup was removed. `sudo simple-panel backup retention --days 7` makes the next backup remove older ones, but only after a new one has succeeded.
- **"No answer within 1m"**: the remote place cannot be reached or refuses the keys. The rest of the message says which. Run `sudo simple-panel backup setup` again to change them.
- **One site fails, the others do not**: the page **Backups** names it with the reason. Its earlier backups stay.
- **"MariaDB does not have the database ... any more"**: the site itself has deleted it, which its database user may do. New backups have everything else. The last one that has the database stays until you decide: restore the databases of the site from it, or delete the database in the panel if it can go.
- **A timer that is off, or a repository that is gone**: `sudo simple-panel setup` can run at any time. It starts the backups again unless you have turned them off, makes a new repository if there is none, and says so.
- **A check has failed**: something in the repository is damaged. Move the directory `/var/backups/simple-panel` away and run `sudo simple-panel setup`, or use another directory for the remote place, so that new backups are good. Keep the old repository: most of it can still be read.
- **A restore was cut off**, for example because the server was restarted: the panel puts the site back as it was within a minute after the start.
- **"... could not all be created again"** after a restore that failed: the tables and files are as before, but MariaDB has refused one of the views, triggers or routines, usually because root had made it and the user of the site may not. The message ends with a command, for example `sudo cat /var/lib/simple-panel/backup/kept/shop-20261223-100000.sql | sudo mariadb shop`. Run it, which also does no harm if some of them exist already, and then apply the site again in the panel.
- **A site stays off after a restore was cut off**: its tables are not back yet, most likely because MariaDB does not run. Until then its PHP and cron jobs do not run, because its files would work on the tables of another time. nginx goes on serving its static files, pages of PHP show an error, and the panel says why. Start MariaDB with `sudo systemctl start mariadb`; the rest happens by itself within a minute. If you want to delete such a site instead, `sudo simple-panel site delete DOMAIN --without-backup` first tells you in which database its tables are and how to copy them.
- **"A place did not answer, so a newer backup may be there"**: the restore goes on with what it has found. If you want the newer one, stop, solve the problem and run the command again.
- **"This backup has settings that this version of the panel does not have"**: a newer version made it. Update the panel first. Otherwise the site could come back without something that restricts who may visit it.
- The details are in the journal: `sudo journalctl -u 'simple-panel-backup*' -u 'simple-panel-restore*'`.

## What has been tried

The recovery on a new server is an automatic test (`TestDisasterRecovery`): one virtual machine is set up, backed up to S3 and deleted; the backups are made to look 60 days old; a second one gets only the data of the S3 server and the recovery key and follows the steps above, except for the DNS, with a scheduled backup before the restore. The tests also restore over SFTP, delete a site and bring it back, fill the disk, break the storage, kill a restore at several points and restart the agent during one.

The S3 server of the tests is [versitygw](https://github.com/versity/versitygw), and the SFTP server is OpenSSH. No commercial provider was tried, and neither were object lock, versioning and the append-only key.
