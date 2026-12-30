# Databases

The databases are MariaDB. Each one belongs to a site and has a user of its own. It is backed up, restored and deleted together with the site.

## Creating a database

1. Open the site and go to **Databases**.
2. Unfold **Add a database** if it is folded, enter a name and a user, and choose **Create**. Small letters, digits and `_` are possible, with a letter at the beginning.
3. Copy the password now. The panel does not store it, and shows it only on this page.

Your application needs these:

| Setting | Value |
|---|---|
| Host | `localhost` |
| Port | `3306` |
| Socket, only if it asks for one | `/run/mysqld/mysqld.sock` |
| Database, user and password | as the page has shown them |

The tab **Databases** has the host, the port and the socket below the list. The name and the user are in the row of the database.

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
2. On the tab **Databases**, unfold **A database program** under **Through SSH**. It has the values that programs such as TablePlus, DBeaver, HeidiSQL and MySQL Workbench ask for, each with a button that copies it.
3. Enter the values below "SSH" where the program asks for an SSH connection, and choose your private key there, the file without `.pub`. In TablePlus, choose "Over SSH" and tick "Use SSH key". In DBeaver, choose the plus sign and then "SSH". In HeidiSQL, open the tab "SSH tunnel" and tick "Use SSH tunnel". In MySQL Workbench, choose the connection method "Standard TCP/IP over SSH". It has no field for the port of SSH: if that is not 22, write it after the server, for example `panel.example.com:2222`.
4. Enter the values below "Database" in the usual fields of the connection, with the password of the database user. The server is `127.0.0.1` there: `localhost` is refused.

If your program has no fields for SSH, unfold **Another program**, copy the command, run it on your computer, and leave it running. Then connect the program to `127.0.0.1`, port `3307`, with the user and the password of the database.

## Other databases

The panel manages only MariaDB. An application can use another database nevertheless, for example PostgreSQL that you have installed on this server or a server of its own. A new site does not reach it at first and gets "Connection refused", see [What a site reaches](sites.md#what-a-site-reaches). PostgreSQL then asks "Is the server running on that host and accepting TCP/IP connections?", although it runs. Allow it on the tab **Network** of the site:

- **On this server:** its port, for example 5432.
- **In a container on this server:** the port that the container publishes, and `127.0.0.1` as the host in the application. The public address of the server does not work for that.
- **On another server in a private network:** its address and its port. The addresses of Tailscale, from `100.64.0.0/10`, count as a private network as well.

A database in the internet needs nothing.

If you have turned on an engine of MariaDB that connects to other servers, such as FEDERATED, CONNECT or SPIDER, each site with a database can reach through it whatever MariaDB reaches, also if its network is closed. They are off unless you turn them on.

## Deleting a database

Unfold **Delete a database** below the list, choose it, enter its name, and choose **Continue**. The next page says what is lost, and asks for a code. This deletes the database with all its data, and its user. Whatever still uses it shows errors from then on, so take it out of the configuration of the application first. What was in it at the last backup of the site can be [restored](backups.md#restoring-a-site) as long as that backup is kept.

## If a database does not work

- **"Access denied":** the user, the password or the name in the configuration of the application is wrong.
- **"Too many connections":** the tab says how many connections each user can have at once. The databases of a site share what one site can have, so it is less with many databases. PHP usually needs one for each request at the same time.
- **MariaDB does not answer:** the page **Server** says whether it runs, and can start it. If it runs, it may only be busy: load the tab again after a minute.
- **The database has the mark "Not complete":** its creation was cut off, or the panel could not note that it was done. **New password** finishes it.
- **The database has the mark "Not deleted":** its last deletion failed or was interrupted. Its user can be gone already, and then programs get "Access denied". Delete it again, or keep it: **New password** brings the user back.
- **The database has the mark "Missing":** MariaDB does not have it any more, for example because the site has deleted it. Its data comes back from a backup. **New password** creates it again, but empty.
