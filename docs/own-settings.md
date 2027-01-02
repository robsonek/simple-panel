# Settings of your own

Some settings are not in the panel. You can make them on the server, in files of your own that the panel never changes.

The files of the panel itself are no place for them: it writes these again within six hours, and whenever you change something that they are about. Then a change of yours is gone, and no copy of it is kept. Most of them begin with `# Managed by simple-panel`. Four come back later: those for logins over SSH, for `sudo` and for the sources of packages when you run `sudo simple-panel setup` again, and the schedule of the backups when you choose one on the page **Backups**.

| What it is about | Where your settings go | So that they count |
|---|---|---|
| nginx, for one site | `/etc/nginx/simple-panel.d/DOMAIN/own.conf` | `sudo simple-panel nginx reload` |
| nginx as a whole | `/etc/nginx/simple-panel.d/all/own.conf` | `sudo simple-panel nginx reload` |
| PHP, for all sites with one version | `/etc/php/VERSION/fpm/conf.d/99-own.ini` for websites, and `/etc/php/VERSION/cli/conf.d/99-own.ini` for cron jobs, programs and SSH | Restart the PHP of the sites on the page **Server**, and programs on the tab **Programs** of their site |
| MariaDB | `/etc/mysql/mariadb.conf.d/99-own.cnf` | Restart MariaDB on the page **Server** |
| PostgreSQL, for all sites together | `/etc/simple-panel/postgresql/own.conf` | Restart the PostgreSQL of the sites on the page **Server** |
| fail2ban | `/etc/fail2ban/jail.local` | Restart fail2ban on the page **Server** |
| The SSH server | `/etc/ssh/sshd_config.d/50-own.conf` | `sudo sshd -t && sudo systemctl reload ssh` |
| The kernel | `/etc/sysctl.d/99-own.conf` | `sudo sysctl --system` |
| A service such as nginx or MariaDB | `sudo systemctl edit nginx` makes the file | Restart the service on the page **Server** |
| Cron jobs that belong to no site | `/etc/cron.d/own`, or `sudo crontab -e` | At once |
| Logs of other programs | `/etc/logrotate.d/own` | With the next rotation |
| Updates | `/etc/apt/apt.conf.d/99-own` | With the next run |

If the panel sets the same thing, its value counts for PHP, SSH and services: the limits of PHP are on the tab **PHP** of a site, and SSH takes the first value that it finds. For MariaDB, PostgreSQL, fail2ban, the kernel and updates, yours counts. So leave `bind-address` of MariaDB and `listen_addresses` and `port` of PostgreSQL alone: the panel looks after them itself. They keep the databases from being reached from outside, or, once one has [direct access](databases.md#direct-access), the firewall does. Settings of the kernel that keep sites apart are turned on again.

## Directives for nginx

Those for one site belong in `/etc/nginx/simple-panel.d/DOMAIN/*.conf`. The directory does not exist until you make it:

```sh
sudo mkdir -p /etc/nginx/simple-panel.d/example.com
sudo nano /etc/nginx/simple-panel.d/example.com/own.conf
sudo simple-panel nginx reload
```

The last command tests everything that nginx uses on this server, and reloads it only if that is right. A plain `sudo nginx -t` looks at another file, which this server does not use, and says nothing about yours.

**If nginx refuses your file,** the sites go on with what nginx has read before. But nothing about a site can be changed until the file is right, and nginx would not start again after a restart of the server. The command and the page of every site say which line it is.

This example works for every kind of site. It keeps other sites from showing yours within their pages:

```nginx
add_header Content-Security-Policy "frame-ancestors 'self'" always;
```

And this one redirects a whole directory:

```nginx
location ^~ /old-shop/ {
    return 301 https://shop.example.com$request_uri;
}
```

Be careful with `location`. What you write there takes the place of what the panel has for these paths: without a `proxy_pass` of your own, a reverse proxy does not pass them on, and a PHP site does not send them to `index.php`. The test does not find that, so look at the site afterwards.

These files are within the `server` block of the site. A site that is disabled does not use them.

### For nginx as a whole

Files in `/etc/nginx/simple-panel.d/all/*.conf` count for all sites. They are within the `http` block, so this is the place for a `map`, a `log_format`, a `limit_req_zone` or a `server` block of your own:

```nginx
map $http_user_agent $bad_bot {
    default      0;
    ~*ExampleBot 1;
}
```

A file for one site can use it then:

```nginx
if ($bad_bot) {
    return 403;
}
```

A directive that the panel has there already, such as `gzip` or `ssl_protocols`, cannot be there twice: nginx says that it is a duplicate. Write that into the file of each site that needs another value.

A site that has [Only https](certificates.md#only-https) turned on sends the headers of `add_header` from both kinds of files. Do not set the same one in both: it would come twice.

Backups have the files of both kinds, but no command brings them back, see [After a recovery](recovery.md#after-a-recovery).

## Settings for PostgreSQL

Each site with a database there has a [PostgreSQL of its own](databases.md#mariadb-or-postgresql), but there is one file for all of them. What you write into it counts for each one by itself. Once a site has such a database, this for example gives each PostgreSQL up to 256 MB of memory for its data:

```sh
echo 'shared_buffers = 256MB' | sudo tee /etc/simple-panel/postgresql/own.conf
```

Then restart the PostgreSQL of the sites on the page **Server**, under **Services**. That tests the file first. If something in it is wrong, PostgreSQL goes on with what it has read before. Correct it soon, because it would not start again after a restart of the server.

To set something for a single database only, log in to the site, connect as the user of the database, and use `ALTER DATABASE`:

```sh
psql -h 127.0.0.1 -U USER -c "ALTER DATABASE NAME SET work_mem = '32MB'" NAME
```

It counts from the next connection on, and is in the backups.

## How long wrong passwords block an address

An address cannot reach SSH for an hour after five wrong passwords within ten minutes. This file changes that:

```sh
sudo nano /etc/fail2ban/jail.local
```

For example, to block it for a day:

```ini
[sshd]
bantime = 1d
```

Then restart fail2ban on the page **Server** under **Services**.

## Rules of nftables

If you use rules of `nftables` besides the firewall of the panel, put them into a table of your own. Load it with a service of your own: the setup turns off `nftables.service` and `firewalld.service`, which remove the rules of all others when they start or stop. The table `simple_panel` belongs to the panel, which writes it again whenever it is changed or gone. `flush ruleset` also removes the rules of the firewall and of fail2ban, and those do not come back by themselves: after that, run `sudo ufw reload && sudo systemctl restart fail2ban`. For a moment, and until the agent runs again if it does not, the sites then [reach everything](sites.md#what-a-site-reaches).

Two things of your own can keep a site from more than the panel does:

- **A program that sets the mark of connections,** such as a VPN client or a routing by rules of your own, can cut a site off from its own helpers, such as the browser that makes PDF files for it.
- **A tunnel with IPsec whose other end has a private address:** the site does not reach what goes through the tunnel.

## Programs of your own

You can install other packages with `apt`, and run services of your own. Give each service a system user of its own, with `sudo useradd --system NAME`, and let it listen at `127.0.0.1` if visitors reach it through a [reverse proxy](sites.md#a-reverse-proxy). For a person, see [Accounts for people](#accounts-for-people).

A new site does not reach such a service directly. If its application needs that, such as a search engine or a mail server, [allow its port](sites.md#an-application-that-needs-more) for this one site.

Do not install another web server or another panel. A MariaDB, MySQL or PostgreSQL of your own belongs into a container, see [A PostgreSQL or MariaDB of your own](databases.md#a-postgresql-or-mariadb-of-your-own-on-this-server). A Redis that you have installed yourself goes on, but then no site can have [one of its own](redis.md).

## Accounts for people

Create an account for a person with `sudo adduser NAME`.

Every account has a number, and those from 20000 to 29999 belong to the sites. Whoever has one counts as a site: he cannot open ports, and is [kept from more than that](security.md#what-a-site-cannot-do). `adduser` takes the lowest number from 1000 on that is free, and the setup keeps `useradd` below them as well, with `UID_MAX` and `GID_MAX` in `/etc/login.defs`. So only choose none of these numbers yourself. If Debian asks what to do with that file when you upgrade it to its next version, keep yours, or run `sudo simple-panel setup` again afterwards.
