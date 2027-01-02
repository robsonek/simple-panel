# Recovery

Stay calm: a restore deletes no backup, and you can repeat every command here, unless its step says otherwise. Which of these do you have?

- **[Only the remote storage and the recovery key](#only-the-remote-storage)** — the server is gone.
- **[Only the old disk, or a copy of `/var/backups/simple-panel`](#only-the-old-disk)** — the server is gone, and there was no remote place.
- **[The server still runs, but one site is broken](#one-site-is-broken)**

## Only the remote storage

You need the recovery key of the lost server, and the data of your storage: for S3 the endpoint, bucket, directory and keys; for SFTP the account.

1. If the old server may still run, turn it off. Two servers must never use the same place.

2. Get a clean server with Debian 13 and enough space for all sites, and install the panel as you did the first time. It shows a new recovery key, which is only for the backups on the new server.

3. Connect the storage, with the same place as on the lost server:

   ```sh
   sudo simple-panel backup setup
   ```

   - It asks for the recovery key: enter that of the **lost** server. Capitals, spaces and dashes do not matter.
   - It asks whether to create a new repository: **stop with Ctrl-C.** The place is mistyped, because there are no backups. Run the command again with the right one.
   - It says that a server has left a lock there, and names it. If that is the old server, it was lost during a backup: enter `yes`. If it is another one, stop with Ctrl-C: either the place is mistyped, or that server uses it as well. Two servers must never share a place, so turn the backups of the other one off first, and then run the command again. If the lock is damaged and names nobody, enter `yes` only if no other server uses this place.
   - For SFTP, it shows a new public key. Add it on the other side.

   At the end, it lists the sites that it has found, with the time of their last backups.

   The new server deletes none of these backups until you say for how long to keep them, see [After a recovery](#after-a-recovery). If the lost server was not to delete anything there, run the setup above once more with `--append-only`.

4. Bring all sites back:

   ```sh
   sudo simple-panel backup restore --all
   ```

   The first site with a database also installs MariaDB or PostgreSQL, whichever it needs, which takes a minute or two. If one site fails, the others go on. The last lines say which and why. Solve that and run the command again.

5. Go on with [After a recovery](#after-a-recovery).

## Only the old disk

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

   In `nano`, Ctrl-O and Enter save the file, and Ctrl-X leaves it.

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

## One site is broken

In the panel, open the site, then **Backups**, and restore one from before the damage. If the panel does not work, do the same on the server. Look at the times first, because the newest backup may already have the damage:

```sh
sudo simple-panel backup list --site shop.example.com
sudo simple-panel backup restore --site shop.example.com --snapshot 0123abcd
```

If the whole directory of a site in `/var/www` is gone, neither works, and the message says what to do. First make sure that the disk with it is mounted (`findmnt`). If the files are really lost, make an empty directory, apply the settings of the site again in the panel (**Overview**), and then restore it:

```sh
sudo mkdir /var/www/shop.example.com
```

The present state is saved first, so you can go back. If that fails because the disk is full, and the present state can go, add `--no-safety-backup`. If the site was deleted, the second command brings it back with everything. In the panel, the page **Backups** does the same, see [A site that was deleted](backups.md#a-site-that-was-deleted).

## After a recovery

1. Open **Sites** in the panel. All of them are there. To look at a site before you change the DNS, add it to the `hosts` file of your computer with the address of the new server.

2. Point the DNS of the domains to the new server. The certificates from the backup work until they expire. The panel orders new ones by itself as soon as the domains lead there.

3. Open your own ports under **Firewall** again. If programs elsewhere have used [direct access](databases.md#direct-access) to a database, turn it on again: they then need the new password, and for PostgreSQL also the new port. An application behind a [reverse proxy](sites.md#a-reverse-proxy) that uses PostgreSQL needs the new port too: the tab **Databases** of its site shows it. If you had nginx directives of your own in `/etc/nginx/simple-panel.d`, take them from a backup of the panel itself, see [below](#reading-a-backup-without-the-panel). Choose one of the lost server by its date: the newest one may be from the new server, which does not have them. If only some addresses could reach the panel, or if it had a password in front of it, [set that up](access.md#a-password-in-front-of-the-panel) again: the new server has neither.

4. **Keep the old recovery key.** The place that you have connected goes on with it, for good. If you came from the remote storage, you have two keys now: the old one for the remote place and the new one for the backups on the server.

5. If the lost server has sent you mails about problems, [set that up](notifications.md#setting-them-up) on the new one as well: the password of the mail server is in no backup.

6. Look at each site soon.

7. Once all sites are back and work, say how many backups are to be kept. The new server does not know the numbers of the lost one, and until then it deletes nothing in the place with the old backups. **The backups beyond these numbers are then deleted for good**, on the server at once and in the remote place with the next backup, and later each day with a new one takes the place of one old day, see [Where backups are, and for how long](backups.md#where-backups-are-and-for-how-long). So take large numbers if you are not sure; you can lower them at any time. If you have the whole old disk, the numbers of the lost server are in `/mnt/etc/simple-panel/backup/retention`. The command says how many backups go in each place and from when the oldest is, and asks before it changes anything. A script has to give `--yes`.

   ```sh
   sudo simple-panel backup retention --days 60 --weeks 8 --months 12
   ```

## Good to know

- A restore creates each site with its user, PHP version (which is installed if it is missing), certificate, files, databases in MariaDB and PostgreSQL, cron jobs, programs and SSH keys. A site that had [Redis](redis.md#backups-and-restores) has it again, but empty, and the first one installs it. If that is not possible, the site comes back without it, and the command says so. If no other site uses that version yet, the extensions of the page **PHP** that it had are added as well. Otherwise, and for extensions that were installed on the server, the command names those that are missing.
- Sites that you had deleted on purpose are left out, as far as their last backup is in this place. If it was only on the lost server, or if you had deleted the site with `--without-backup`, it comes back, and you can delete it again. For a single site, use `--site DOMAIN` instead of `--all`, or the page **Backups** in the panel.
- It is safe to wait: the backups of a site that is not restored yet stay. Only those that are older than the number of days before its last backup go, unless they are kept for a week or month, and those of a site that had been deleted, once you have said for how long to keep backups. But do not create a site by hand first and leave it like that: the panel then makes backups of the empty site, and after about two weeks these have taken the place of the real ones, except for those of weeks and months if you keep some. The panel asks before it creates a site of which there are backups.
- **If you have created a site by hand already**, delete it and restore the real one from an older backup, because the newest ones are those of the empty site. In the panel, the page **Backups** then lists it under **Not on this server**, and you choose the backup by its date. On the server, `sudo simple-panel backup list --site DOMAIN` shows all with their dates and sizes, and `sudo simple-panel backup restore --site DOMAIN --snapshot ID` brings one back, with its settings, cron jobs and SSH keys. Do not wait with that. If the empty site was deleted in the panel, that has made a last backup of it, and 14 days later, or whatever number of days you have said, all backups of that name go, also those of the lost server. `backup restore --all` does not bring back the real one either: it leaves out a site that was deleted, or takes the newest backup.
- The new server also needs an SSH server that is fit for sites, as after the setup. Otherwise the keys of a site are stored, but nobody can log in to it with them until that is solved, and the message says what to do.
- A site that is a proxy to a name, and not to an address, needs a name server that nginx can use on the new server. Without one, it is not restored, and the message says what to do.
- If the PHP version of an old backup cannot be installed any more, the site cannot be restored as it was. Create it by hand with a newer version, and take the files and databases from the backup, see below. Settings, cron jobs, programs and SSH keys have to be entered again; `site.json` in the backup has them.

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

The host of a snapshot is the domain of the site, or `simple-panel` for the panel itself. A site has `/files`, `/site.json`, and each database as `/databases/NAME.sql` from MariaDB or `/databases/NAME.pgdump` from PostgreSQL; the panel has `/panel`, `/config` and `/nginx`. `site.json` and `/config` have private keys, so take care where you put them.

A snapshot in which files are missing because they could not be read is marked by another one, with the host `simple-panel-incomplete` and the ID of the bad one in its tag. The panel never uses such a snapshot. If you restore by hand, look at the tags first.

The files `/databases/NAME.sql` have what a site has written. **Load one only as the user of its own database and never as root of MariaDB**: somebody who has broken into the site can hide statements in it that would then run with all rights. This is how the panel would do it by hand:

```sh
sudo cat /tmp/shop/databases/shop.sql | mariadb --sandbox --binary-mode --skip-local-infile --user=shop --password shop
```

The files `/databases/NAME.pgdump` are made by `pg_dump` in its format "custom", which `pg_restore` of PostgreSQL 19 or later reads. Load one only as the user of its own database as well, and never as `postgres`. First have an empty database with its user: on a server with the panel, create it on the tab **Databases** of the site. Each site reaches only its own PostgreSQL, so run this as the user of the site, for example over SSH, once you have copied the file there. It asks for the password of the database:

```sh
/usr/lib/postgresql/19/bin/pg_restore --no-owner --no-privileges --exit-on-error --host=127.0.0.1 --username=shop --dbname=shop shop.pgdump
```

If it stops with an error, the database has only a part. Delete it, and begin again with an empty one. If somebody has set something for good with `ALTER ROLE` or `ALTER DATABASE`, such as `search_path`, it is not in this file but in `site.json`, as `Settings` of the database.

As long as the server works, you can look the key up there: `sudo cat /etc/simple-panel/backup/local.key` for the backups on the server and `/etc/simple-panel/backup/remote.key` for the remote ones. They differ only on a server that has taken over an older repository.

## What has been tried

The recovery on a new server is an automatic test (`TestDisasterRecovery`): one virtual machine is set up, backed up to S3 and deleted; the backups are made to look 60 days old; a second one gets only the data of the S3 server and the recovery key and follows the steps above, except for the DNS, with two scheduled backups before the restore, and the old server is lost in the middle of a prune, so its lock is still there. Another test does the same with nothing but a copy of `/var/backups/simple-panel`, and one brings back a server whose disk is nearly full. These tests take the commands from this page. The tests also restore over SFTP, delete a site and bring it back, fill the disk, break the storage, kill a restore at several points and restart the agent during one.

The S3 server of the tests is [versitygw](https://github.com/versity/versitygw), and the SFTP server is OpenSSH. No commercial provider was tried, and neither were object lock, versioning and the append-only key.
