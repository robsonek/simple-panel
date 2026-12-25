# Databases

The databases are MariaDB. Each one belongs to a site and has a user of its own. It is backed up, restored and deleted together with the site.

## Creating a database

1. Open the site and go to **Databases**.
2. Enter a name and a user under **Add a database**, and choose **Create**. Small letters, digits and `_` are possible, with a letter at the beginning.
3. Copy the password now. The panel does not store it, and shows it only on this page.

Your application needs these:

| Setting | Value |
|---|---|
| Host | `localhost` |
| Port | `3306` |
| Socket, only if it asks for one | `/run/mysqld/mysqld.sock` |
| Database, user and password | as the page has shown them |

The user can do everything in this database and nothing outside of it. A site can have 20 databases.

## A lost password

Choose **New password** beside the database. Programs with the old password are cut off at once, so enter the new one in their configuration right after that.

## Copying data

Log in with the command from the tab **SSH** of the site. This writes a database into a file:

```sh
mariadb-dump --single-transaction --routines --events -u USER -p DATABASE > dump.sql
```

This reads such a file, for example the one of a site that you move here:

```sh
mariadb -u USER -p DATABASE < dump.sql
```

Both ask for the password of the database. Copy the file over SFTP, and delete it afterwards. Never put it into the public directory.

## Using a database program on your computer

MariaDB accepts connections only from the server itself. A program on your computer reaches it through SSH:

1. Add your key on the tab **SSH** of the site, if it is not there yet.
2. On the tab **Databases**, copy the command for the tunnel under **From your computer**. Run it on your computer, and leave it running.
3. Connect the program to `127.0.0.1`, port `3307`, with the user and the password of the database.

## Deleting a database

Choose it at the end of the tab, enter its name and a code, and choose **Delete database**. This deletes the database with all its data, and its user. What was in it at the last backup of the site can be [restored](backups.md#restoring-a-site) as long as that backup is kept.

## If a database does not work

- **"Access denied":** the user, the password or the name in the configuration of the application is wrong.
- **"Too many connections":** the tab says how many connections each user can have at once. The databases of a site share what one site can have, so it is less with many databases. PHP usually needs one for each request at the same time.
- **MariaDB does not answer:** the page **Server** says whether it runs, and can start it.
- **The database has the mark "Missing":** MariaDB does not have it any more, for example because the site has deleted it. Its data comes back from a backup. **New password** creates it again, but empty.
