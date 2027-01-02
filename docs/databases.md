# Databases

A database is on MariaDB or on PostgreSQL. Each one belongs to a site and has a user of its own. It is backed up, restored and deleted together with the site. MariaDB and PostgreSQL come to the server with the first database that needs them, and then stay.

## Creating a database

1. Open the site and go to **Databases**.
2. Unfold **Add a database** if it is folded, and choose the **Kind**. **MariaDB** is right for WordPress and most PHP applications. Choose **PostgreSQL** only if the application needs it.
3. Enter a name and a user, and choose **Create**. Small letters, digits and `_` are possible, with a letter at the beginning.
4. If the server does not have MariaDB or PostgreSQL yet, the next page asks whether to install it. Choose **Install MariaDB** or **Install PostgreSQL**, wait for the job, and go back from there: the form is filled in, so only choose **Create** once more.
5. Copy the password now. The panel does not store it, and shows it only on this page.

Your application needs these:

| Setting | MariaDB | PostgreSQL |
|---|---|---|
| Host | `localhost` | `127.0.0.1` |
| Port | `3306` | `5432` |
| Socket, only if it asks for one | `/run/mysqld/mysqld.sock` | none |
| Database, user and password | as the page has shown them | as the page has shown them |

The tab **Databases** has the host, the port and the socket below the list. The name and the user are in the row of the database.

Behind a [reverse proxy](sites.md#a-reverse-proxy), the application runs outside of the site, so it finds PostgreSQL at another port: take the one that the tab shows. After a restore on another server it is another one again.

The user can do everything in this database and nothing outside of it. A site can have 20 databases.

Over SSH, the site can also be the user `postgres` of its PostgreSQL, who may do everything there. What only he can add to a database, for example the extension `dblink`, is in the backups, but the panel cannot restore a database that has it: the restore stops, and the site is as it was before. So do without that.

PHP needs the extension **pgsql** for PostgreSQL. If the version of the site does not have it, the tab says so and leads to the page **PHP**.

## A lost password

Choose **New password** beside the database. Programs with the old password are cut off at once, so enter the new one in their configuration right after that.

## Copying data

Log in with the command from the tab **SSH** of the site. The first of these commands writes a database into a file, and the second one reads such a file, for example that of a site that you move here. For MariaDB:

```sh
mariadb-dump --single-transaction --routines --events -u USER -p DATABASE > dump.sql
mariadb -u USER -p DATABASE < dump.sql
```

For PostgreSQL:

```sh
pg_dump --clean --if-exists --no-owner -h 127.0.0.1 -U USER DATABASE > dump.sql
psql -h 127.0.0.1 -U USER DATABASE < dump.sql
```

Each asks for the password of the database. Copy the file over SFTP, and delete it afterwards. Never put it into the public directory.

## Using a database program on your computer

A program on your computer reaches your databases through SSH, from any address and with your key. That is the safest way, so take [direct access](#direct-access) only for a program that cannot do this.

1. Add your key on the tab **SSH** of the site, if it is not there yet.
2. On the tab **Databases**, unfold **A database program** under **Through SSH**. It has the values that programs such as TablePlus, DBeaver, HeidiSQL, MySQL Workbench and pgAdmin ask for, each with a button that copies it.
3. Enter the values below "SSH" where the program asks for an SSH connection, and choose your private key there, the file without `.pub`. In TablePlus, choose "Over SSH" and tick "Use SSH key". In DBeaver, choose the plus sign and then "SSH". In HeidiSQL, open the tab "SSH tunnel" and tick "Use SSH tunnel". In MySQL Workbench, choose the connection method "Standard TCP/IP over SSH". It has no field for the port of SSH: if that is not 22, write it after the server, for example `panel.example.com:2222`. In pgAdmin, open the tab "SSH Tunnel".
4. Enter the values below "MariaDB" or "PostgreSQL" in the usual fields of the connection, with the password of the database user. The server is `127.0.0.1` there: `localhost` is refused.

If your program has no fields for SSH, unfold **Another program**, copy the command, run it on your computer, and leave it running. Then connect the program to `127.0.0.1`, with the port that stands below the command: `3307` for MariaDB and `5433` for PostgreSQL. The user and the password are those of the database.

## Direct access

Another server, or a program that cannot go through SSH, can reach a database without it, from the addresses that you enter:

1. On the tab **Databases**, choose **Turn on** beside the database under **Direct access**.
2. Enter the addresses. The one that you are using now is there already. The address of a connection at home often changes: go through SSH then.
3. Choose what they can do. **Only read** is enough for reports and for looking around.
4. Choose **Continue**. The next page says what happens, and asks for a code. If no database on MariaDB had direct access before, MariaDB is restarted, and for some seconds no site on the server reaches its database. With PostgreSQL, only that of this site is restarted, and only the site itself can notice it.
5. Copy the password now. It is shown only once, the first time, and stays the same if you turn the access off and on again. If somebody else may know it, choose **New password** before you turn it on again: that works while the access is off as well. The user is the name of the database with `-remote` behind it. The user and the password of the application stay as they are.
6. Enter the values in the program: they are behind **Change** in the row of the database, each with a button that copies it. The port is 3306 for MariaDB. For PostgreSQL, each site has another one. Turn on SSL there, because nobody gets in without it. In DBeaver and HeidiSQL it is off at first: both have a tab "SSL" in the settings of the connection.

What to know about it:

- **It needs the firewall.** Only the firewall keeps other addresses out. As long as it is off, or lets everybody in, direct access is closed. It opens again by itself within a minute after that is solved. The same holds if the panel cannot check the firewall: the row says **Closed** then, and why. If it says **Not known**, a rule that somebody has made with `ufw` can let in others at the port as well: it is on the page **Firewall** under **Other rules**.
- **The program can check the server.** SSL alone keeps others from reading along, but does not notice if somebody poses as your server. See [Checking the certificate](#checking-the-certificate).
- **On MariaDB, all databases share the addresses.** Each can have at most 32 addresses and networks, and all together 100. The firewall only knows who may reach MariaDB, and not which database he wants. So whoever may use one database also gets into any other one with direct access whose password he knows. Every site on this server reaches MariaDB as well. So taking an address off the list is not enough if somebody is to be out for good: choose **New password** after that.
- **On PostgreSQL, each database has its own addresses.** Whoever is let in for one reaches no other one, and no other site. The limits are the same, for each site by itself.
- **On PostgreSQL, Only read reads every row.** That is so also in tables with rules for rows, which the application may have made on purpose: give nobody this access who must not see all. A function of the application that changes something by itself (`SECURITY DEFINER`) still does that.
- **The port for PostgreSQL belongs to this site on this server.** After a restore on another server, or of a site that was deleted, direct access is off. Once you turn it on again, the port, the password and the certificate are other ones.
- **The site can open its own PostgreSQL further.** Whoever breaks into it can let in others there, also without a password, but only from the addresses that you have entered, and only to the data of this site.
- **It goes on while the site is disabled.** To close it as well, choose **Turn off** beside the database.
- **You hear of it if it does not work.** If nobody gets in for longer than a minute or two although it is on, or if somebody may still get in although it is off, the **Dashboard** says so, and a [mail](notifications.md) as well.
- **The site can see who comes.** A trigger in the database can write down from which address somebody has changed something. Whoever breaks into the site can do that as well.
- **On MariaDB, what is made through it needs its rights.** That is so for views, triggers, routines and events. As long as there are any, it cannot be changed to **Only read**: the job names them. Create them again as the user of the application first.

To change the addresses, choose **Change** beside the database. **New password** and **Turn off** are there as well. If one of these takes something away from somebody, his connections end. Those of others can end with them, also at other databases, and connect again at once. On MariaDB, an address that is still on the list of another database can stay connected: **New password** ends that as well. Once the last database on PostgreSQL is closed, that of this site is restarted again.

### Checking the certificate

The panel makes a certificate for MariaDB, and one for the PostgreSQL of each site, that stays the same for ten years. With it, a program connects only to your server:

1. Behind **Change** in the row of the database, choose **Download** beside **CA certificate**. The file has no secret in it.
2. Choose this file in the program, and turn on the check there. Choose it only in the program: your computer does not need to trust it.

| Program | Where the file goes | What to choose |
|---|---|---|
| TablePlus | "CA Cert" beside "SSL keys" | the SSL mode "VERIFY-SERVER-CERT", or "VERIFY-CA" for a connection of the type MySQL |
| DBeaver | "CA certificate" on the tab "SSL" | "Verify server certificate" |
| HeidiSQL | "SSL CA certificate" on the tab "SSL" | the check of the CA |
| MySQL Workbench | "SSL CA File" on the tab "SSL" | "Require and Verify CA" for "Use SSL" |
| pgAdmin | "Root certificate" on the tab "Parameters" | "verify-ca" for "SSL mode" |
| `psql` on a command line | `sslrootcert=simple-panel-ca.pem` | `sslmode=verify-ca` |
| `mariadb` on a command line | `--ssl-ca=simple-panel-ca.pem` | `--ssl-verify-server-cert` |

If the program also compares the name, connect to the domain of the panel. Without a domain, the certificate has the addresses that the server has when it is made, but none that is added later or that only your provider knows. For such an address, take a check without the name.

The panel makes a new certificate a month before the old one ends, when the panel gets another domain, when the main address of a server without a domain changes, or when the server was set up again. Download it again then. If **CA certificate** says that it is available after the next restart of MariaDB, MariaDB still uses one of its own, which changes at each start: that is so if direct access was on before the panel had version 0.8.1. You can restart MariaDB on the page **Server** when it suits you.

The `mariadb` client from version 11.4 on checks the server by the password, also without this file.

## Other databases

The panel manages only MariaDB and PostgreSQL. An application can use another database nevertheless, for example MongoDB on this server or PostgreSQL on a server of its own. A new site does not reach it at first and gets "Connection refused", see [What a site reaches](sites.md#what-a-site-reaches). Allow it on the tab **Network** of the site:

- **On this server:** its port, for example 27017.
- **In a container on this server:** the port that the container publishes, and `127.0.0.1` as the host in the application. The public address of the server does not work for that.
- **On another server in a private network:** its address and its port. The addresses of Tailscale, from `100.64.0.0/10`, count as a private network as well.

A database in the internet needs nothing.

If you have turned on an engine of MariaDB that connects to other servers, such as FEDERATED, CONNECT or SPIDER, each site with a database can reach through it whatever MariaDB reaches. They are off unless you turn them on.

## Deleting a database

Unfold **Delete a database** below the list, choose it, enter its name, and choose **Continue**. The next page says what is lost, and asks for a code. This deletes the database with all its data, and its user. Whatever still uses it shows errors from then on, so take it out of the configuration of the application first. What was in it at the last backup of the site can be [restored](backups.md#restoring-a-site) as long as that backup is kept.

## If a database does not work

- **"Access denied":** the user, the password or the name in the configuration of the application is wrong.
- **"Can't connect" from another address:** the address is not in the list under **Direct access**, or has changed. The row of the database says if something is wrong on the server, or that the firewall has no rules for IPv6: enter an IPv4 address then.
- **"Access denied" from another address:** SSL is off in the program, or the user or the password is wrong. The user ends with `-remote`. If it says that the account is locked, direct access is off or the firewall is.
- **"Too many connections" or "remaining connection slots are reserved":** the tab says how many connections there can be at once. In MariaDB each user has a number of his own. The databases of a site share what one site can have, so it is less with many databases, and direct access counts as one more. In PostgreSQL all users of the site share one number. PHP usually needs one for each request at the same time.
- **MariaDB or PostgreSQL does not answer:** the page **Server** says whether it runs, and can start it. If it runs, it may only be busy: load the tab again after a minute.
- **"No space left on device":** the disk is full. PostgreSQL then refuses what needs more room, or stops. If the server is restarted meanwhile, no site gets to its databases there. You need not do anything but [make room](backups.md#the-disk-is-full): PostgreSQL starts again by itself within a minute or two after that, with everything that it had confirmed.
- **The database has the mark "Not complete":** its creation was cut off, or the panel could not note that it was done. **New password** finishes it.
- **The database has the mark "Not deleted":** its last deletion failed or was interrupted. Its user can be gone already, and then programs get "Access denied". Delete it again, or keep it: **New password** brings the user back.
- **The database has the mark "Missing":** the server does not have it any more, for example because the site has deleted it. Its data comes back from a backup. **New password** creates it again, but empty.
