# Databases

A site can have databases in MariaDB and in PostgreSQL. Each one has a user of its own, and is backed up, restored and deleted together with the site.

## MariaDB or PostgreSQL

Take MariaDB for WordPress and most PHP applications. Take PostgreSQL only if the application needs it, or if its makers recommend it. The panel cannot turn a database of one kind into one of the other, so choose before you fill it.

Neither of them is on the server until the first database needs it. The panel then asks whether to install it. Afterwards it stays, and gets its updates like everything else.

| | MariaDB | PostgreSQL |
|---|---|---|
| How many there are | one for all sites | one for each site that has a database there |
| On the disk, without any data | about 400 MB | about 120 MB, and 40 MB more for each of these sites |
| Memory as long as nobody uses it | about 200 MB | about 20 MB for each of these sites |
| If a site demands too much of it | others may have to wait | only this site has to |

## Creating a database

1. Open the site and go to **Databases**.
2. Unfold **Add a database** if it is folded, and choose the **Kind**.
3. Enter a name and a user, and choose **Create**. Small letters, digits and `_` are possible, with a letter at the beginning. A name can be there only once on the server, whatever the kind.
4. If the server does not have MariaDB or PostgreSQL yet, the next page asks about that. Choose **Install MariaDB** or **Install PostgreSQL**. It takes about a minute, and the sites go on. Then choose **Create the database** on the page of the job: the form is filled in, so only choose **Create** once more.
5. Copy the password now. The panel does not store it, and shows it only on this page.

Your application needs these:

| Setting | MariaDB | PostgreSQL |
|---|---|---|
| Host | `127.0.0.1` | `127.0.0.1` |
| Port | `3306` | `5432` |
| Socket, only if it asks for one | `/run/mysqld/mysqld.sock` | none |
| Database, user and password | as the page has shown them | as the page has shown them |

The tab **Databases** has the host and the port below the list. The name and the user are in the row of the database. [Laravel](laravel.md#from-an-empty-site-to-laravel) has the lines for both kinds, and [WordPress](wordpress.md) needs MariaDB. For MariaDB, `localhost` works as well: PHP then takes the socket.

**For PostgreSQL, PHP needs an extension.** If the version of the site does not have **pgsql** yet, the tab says so and leads to the page **PHP**, where you add it.

**For the application behind a [reverse proxy](sites.md#a-reverse-proxy), PostgreSQL has another port.** That application is a service of its own and no part of the site, so 5432 does not lead it there. Take the port that the tab shows. It is another one after a restore on another server.

The user can do everything in this database and nothing outside of it. A site can have 20 databases, of both kinds together.

### Extensions of PostgreSQL

The user of a database can add those that PostgreSQL itself counts as safe, such as `citext`, `hstore`, `pg_trgm`, `pgcrypto`, `unaccent` and `uuid-ossp`. Most applications do that by themselves. What does not come with PostgreSQL, such as PostGIS and pgvector, is not there.

Over SSH, a site can also be `postgres`, the administrator of its PostgreSQL. Do not use that to add anything to a database, such as the extension `dblink`: it would be in the backups, but the panel could not restore a database that has it.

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
4. Choose **Continue**. The next page says what happens, and asks for a code. For the first database that you open, MariaDB or the PostgreSQL of this site has to be restarted, see [below](#what-differs-between-the-two).
5. Copy the password now. It is shown only once, the first time, and stays the same if you turn the access off and on again. If somebody else may know it, choose **New password** before you turn it on again: that works while the access is off as well. The user is the name of the database with `-remote` behind it. The user and the password of the application stay as they are.
6. Enter the values in the program: they are behind **Change** in the row of the database, each with a button that copies it. Turn on SSL there, because nobody gets in without it. In DBeaver and HeidiSQL it is off at first: both have a tab "SSL" in the settings of the connection.

To change the addresses, choose **Change** beside the database. **New password** and **Turn off** are there as well. If one of these takes something away from somebody, his connections end. Those of others can end with them, also at other databases, and connect again at once.

What to know about it:

- **It needs the firewall.** Only the firewall keeps other addresses out. As long as it is off, or lets everybody in, direct access is closed. It opens again by itself within a minute after that is solved. The same holds if the panel cannot check the firewall: the row says **Closed** then, and why. If it says **Not known**, a rule that somebody has made with `ufw` can let in others at the port as well: it is on the page **Firewall** under **Other rules**.
- **The program can check the server.** SSL alone keeps others from reading along, but does not notice if somebody poses as your server. See [Checking the certificate](#checking-the-certificate).
- **It goes on while the site is disabled.** To close it as well, choose **Turn off** beside the database.
- **You hear of it if it does not work.** If nobody gets in for longer than a minute or two although it is on, or if somebody may still get in although it is off, the **Dashboard** says so, and a [mail](notifications.md) as well.
- **The site can see who comes.** A trigger in the database can write down from which address somebody has changed something. Whoever breaks into the site can do that as well.

### What differs between the two

| | MariaDB | PostgreSQL |
|---|---|---|
| Port | 3306 for all sites | another one for each site. It is behind **Change** |
| When you open the first database | MariaDB is restarted, and for some seconds no site on the server reaches its database | only the PostgreSQL of this site is restarted, and no other site notices it |
| When you close the last one | no restart | the PostgreSQL of this site is restarted again |
| Where an address gets | to the sign-in of every database with direct access | only to the database for which you have entered it |
| How many addresses and networks | 32 for a database, and 100 for the whole server | 32 for a database, and 100 for the whole site |

On MariaDB:

- **If somebody is to be out for good, choose New password as well.** To take his address off the list is not enough: it can still be on that of another database, and every site on this server reaches MariaDB too.
- **What is made through direct access needs its rights.** That is so for views, triggers, routines and events. As long as there are any, it cannot be changed to **Only read**: the job names them. Create them again as the user of the application first.

On PostgreSQL:

- **Only read shows every row.** That is so also in tables with rules for rows, which the application may have made on purpose: give nobody this access who must not see all. A function of the application that changes something by itself (`SECURITY DEFINER`) still does that.
- **The site can open its own PostgreSQL further.** Whoever breaks into it can let in others there, also without a password, but only from the addresses that you have entered, and only to the data of this site.
- **The port belongs to this site on this server.** After a restore on another server, or of a site that was deleted, direct access is off. If you turn it on again, the port, the password and the certificate are other ones, so enter them in the programs anew.

### Checking the certificate

The panel makes a certificate that stays the same for ten years: one for MariaDB, and one for the PostgreSQL of each site. With it, a program connects only to your server:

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

An application can also use a database that the panel does not manage, for example MongoDB on this server or PostgreSQL on a server of its own. A new site does not reach it at first and gets "Connection refused", see [What a site reaches](sites.md#what-a-site-reaches). Allow it on the tab **Network** of the site:

- **On this server:** its port, for example 27017.
- **In a container on this server:** the port that the container publishes, and `127.0.0.1` as the host in the application. The public address of the server does not work for that.
- **On another server in a private network:** its address and its port. The addresses of Tailscale, from `100.64.0.0/10`, count as a private network as well.

A database in the internet needs nothing.

### A PostgreSQL or MariaDB of your own on this server

The panel never touches it. Put it into a container, because then the panel can still install its own:

- **PostgreSQL in a container:** publish it at `127.0.0.1` with another port than 5432, for example 5433, and allow that one on the tab **Network**. With 5432, a site has either this exception or databases in PostgreSQL of the panel, and the panel refuses the second of the two: a site with such a database always gets to its own at `127.0.0.1` with this port.
- **MariaDB or MySQL in a container:** publish it at another port than 3306, for example 3307, and allow that one. The port 3306 is for MariaDB of the panel, which cannot be installed as long as something else has it.
- **From packages:** the panel then does not install its own of the same kind beside it, for any site, and names the package that is in the way.

### Engines of MariaDB that connect to other servers

If you have turned on one of them, such as FEDERATED, CONNECT or SPIDER, each site with a database in MariaDB can reach through it whatever MariaDB reaches. They are off unless you turn them on.

## Deleting a database

Unfold **Delete a database** below the list, choose it, enter its name, and choose **Continue**. The next page says what is lost, and asks for a code. This deletes the database with all its data, and its user. Whatever still uses it shows errors from then on, so take it out of the configuration of the application first. What was in it at the last backup of the site can be [restored](backups.md#restoring-a-site) as long as that backup is kept.

Once the last database of a site in PostgreSQL is deleted, its PostgreSQL goes as well, unless the site has made other databases there that the panel does not list. MariaDB stays on the server, and so do the programs of PostgreSQL.

## If a database does not work

- **"Access denied", or "password authentication failed":** the user, the password or the name in the configuration of the application is wrong.
- **"could not find driver":** PHP of the site lacks the extension **pgsql**. Add it on the page **PHP**.
- **"Connection refused" at `127.0.0.1` with port 5432:** the site has no database in PostgreSQL, or its PostgreSQL does not run. The application behind a reverse proxy needs another port, which the tab shows.
- **"Can't connect", "Connection refused" or a timeout from another address:** the address is not in the list under **Direct access**, or has changed. For PostgreSQL, look at the port as well. The row of the database says if something is wrong on the server, or that the firewall has no rules for IPv6: enter an IPv4 address then.
- **"Access denied" or "no pg_hba.conf entry" from another address:** SSL is off in the program, or the user, the password or the name of the database is wrong. The user ends with `-remote`. If MariaDB says that the account is locked, direct access is off or the firewall is.
- **"Too many connections" or "remaining connection slots are reserved":** the tab says how many connections there can be at once. PHP usually needs one for each request at the same time. In MariaDB each user has a number of his own. The databases of a site share what one site can have, so it is less with many databases, and direct access counts as one more. In PostgreSQL all users of the site share one number.
- **MariaDB or PostgreSQL does not answer:** the page **Server** says whether it runs, and can start it. If it runs, it may only be busy: load the tab again after a minute. The server asks each of them once a minute, and if one has not answered twice in a row, the dashboard says so, and a [mail](notifications.md) as well if you get any. **Restart** on the page **Server** ends whatever keeps it busy. A MariaDB that gives no answer and has not ended after a minute is killed, and repairs its data when it starts again. MariaDB is not restarted while a backup, a restore or an update is at work, and the PostgreSQL of a site not while a backup, a restore or a change of this site is.
- **PostgreSQL of a site does not run any more, also not after Restart:** [restore the databases](backups.md#restoring-a-site) of the site from a backup, which gives it a new PostgreSQL. Without a backup, or to delete such a database, move its data away on the server. In both commands, `USER` is the system user of the site, which the tab **SSH** shows: `sudo systemctl stop sp-postgresql-USER` and then `sudo mv /var/lib/simple-panel/postgresql/USER /root/`. Then delete the database in the panel. Why it does not run is in its log: `sudo journalctl -u sp-postgresql-USER`.
- **"No space left on device":** the disk is full. PostgreSQL then refuses what needs more room, or stops, and if the server restarts meanwhile, it does not start. You need not do anything but [make room](backups.md#the-disk-is-full): PostgreSQL goes on by itself within a minute or two after that, with everything that it had confirmed.
- **The database has the mark "Not complete":** its creation was cut off, or the panel could not note that it was done. **New password** finishes it.
- **The database has the mark "Not deleted":** its last deletion failed or was interrupted. Its user can be gone already, and then programs get "Access denied". Delete it again, or keep it: **New password** brings the user back.
- **The database has the mark "Missing":** the server does not have it any more, for example because the site has deleted it. Its data comes back from a backup. **New password** creates it again, but empty.
