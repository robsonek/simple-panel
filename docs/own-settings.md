# Settings of your own

Some settings are not in the panel. You can make them on the server, in files of your own that the panel never changes.

The files of the panel itself are no place for them: it writes these again within six hours, and whenever you change something that they are about. Then a change of yours is gone, and no copy of it is kept. Most of them begin with `# Managed by simple-panel`. Four come back later: those for logins over SSH, for `sudo` and for the sources of packages when you run `sudo simple-panel setup` again, and the schedule of the backups when you choose one on the page **Backups**.

| What it is about | Where your settings go | So that they count |
|---|---|---|
| nginx, for one site | `/etc/nginx/simple-panel.d/DOMAIN/own.conf` | `sudo simple-panel nginx reload` |
| nginx as a whole | `/etc/nginx/simple-panel.d/all/own.conf` | `sudo simple-panel nginx reload` |
| PHP, for all sites with one version | `/etc/php/VERSION/fpm/conf.d/99-own.ini` for websites, and `/etc/php/VERSION/cli/conf.d/99-own.ini` for cron jobs, programs and SSH | Restart the PHP of the sites on the page **Server**, and programs on the tab **Programs** of their site |
| MariaDB | `/etc/mysql/mariadb.conf.d/99-own.cnf` | Restart MariaDB on the page **Server** |
| fail2ban | `/etc/fail2ban/jail.local` | Restart fail2ban on the page **Server** |
| The SSH server | `/etc/ssh/sshd_config.d/50-own.conf` | `sudo sshd -t && sudo systemctl reload ssh` |
| The kernel | `/etc/sysctl.d/99-own.conf` | `sudo sysctl --system` |
| A service such as nginx or MariaDB | `sudo systemctl edit nginx` makes the file | Restart the service on the page **Server** |
| Cron jobs that belong to no site | `/etc/cron.d/own`, or `sudo crontab -e` | At once |
| Logs of other programs | `/etc/logrotate.d/own` | With the next rotation |
| Updates | `/etc/apt/apt.conf.d/99-own` | With the next run |

If the panel sets the same thing, its value counts for PHP, SSH and services: the limits of PHP are on the tab **PHP** of a site, and SSH takes the first value that it finds. For MariaDB, fail2ban, the kernel and updates, yours counts. So leave `bind-address` of MariaDB alone, which keeps the databases from being reached from outside. Settings of the kernel that keep sites apart are turned on again.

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

Backups have the files of both kinds, but no command brings them back, see [After a recovery](recovery.md#after-a-recovery).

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

Do not install another web server, another database or another panel. A Redis that you have installed yourself goes on, but then no site can have [one of its own](redis.md).

## Accounts for people

Create an account for a person with `sudo adduser NAME`. Every account has a number, and those from 20000 to 29999 are for sites, which cannot open ports and are [kept from more than that](security.md#what-a-site-cannot-do). `adduser` takes a low number. `useradd` can take one of these, unless [a setting of the server](server.md#the-numbers-of-accounts) keeps it from that.

An account of a person that has such a number is no site for the panel: it can open ports and reach the network, no site gets its number, and nothing of it is ended when a site is deleted. For an account that is new, that can take five minutes. The page **Server** names it. Two things are different:

- An account whose name begins with `sp_`, and a process with such a number but without an account in `/etc/passwd`, for example in a container, count as a site and are kept from the same. So do the accounts of a directory such as LDAP that have such a number: give them others there. A new site takes a number that none of them has.
- An account with the number of a site counts as that site in everything: it is kept from the same, its SSH sessions end with those of the site, and the panel deletes and restores the site only once this has changed. That only happens if somebody has used `useradd -o`, or has deleted the user of a site by hand. The page **Server** names such an account too.

You can give an account another number. Here, `jan` has the number 20001 and gets 1500. Log in with another account that may use `sudo`, and look first whether 1500 is free. This has to print nothing:

```sh
getent passwd 1500; getent group 1500
```

Then look who has the number 20001. The first line names the accounts, and the second one a site, if there is one:

```sh
getent passwd 20001; getent passwd | grep ':x:20001:'
sudo grep -B 1 '"UID": 20001$' /var/lib/simple-panel/accounts.json
```

- **Only `jan` is there:** go on with the commands below.
- **`jan` and a site, but no account that begins with `sp_`:** somebody has deleted the user of the site. Go on with the commands below as well, and then apply the settings of the site again or delete it.
- **`jan` and an account that begins with `sp_`:** the two share the number, and the commands below do not work. Delete the account with `sudo userdel --force jan`, also if he is logged in. His files stay, and they still belong to the site: look through them, and then create the account anew with `sudo adduser jan`.

Most accounts have a group with their own name and number. With `useradd --gid`, `jan` can also have one of another name, or one that he shares with others. `id jan` shows it at `gid=`. That needs nothing of you: the commands below change the number of a group only if it is 20001 as well, whatever its name is, and all its members stay in it. Those who are logged in then have to log in again to use the files of the group. A group of a site they leave alone.

The first of these lines ends everything that runs with this number. The others change the account, and then find the other files that belong to it. They leave out the places of sites, and each only runs if those before it have worked:

```sh
sudo pkill -KILL -U 20001; sleep 1
places='/var/(www|log/simple-panel|lib/simple-panel|backups/simple-panel)|/etc/(simple-panel|ssh/authorized_keys\.d)|.*/systemd-private-[^/]*'
group=$(getent group 20001 1500 | grep -v '^sp_' | cut -d: -f1)
sudo usermod --uid 1500 jan &&
  sudo find / -ignore_readdir_race -xdev -regextype posix-extended -regex "${places:?}" -prune -o -uid 20001 -execdir chown -h 1500 {} + &&
  if [ -n "$group" ]; then
    sudo groupmod --gid 1500 "$group" &&
      sudo find / -ignore_readdir_race -xdev -regextype posix-extended -regex "${places:?}" -prune -o -gid 20001 -execdir chgrp -h 1500 {} +
  fi
```

If it says that the user is "currently used by process", something of `jan` has started again, for example a cron job or a service. Stop that first, and then run all lines again. Do that as well if one of the others fails, for example because a file has just disappeared: what is done already stays as it is. If `/home` or another directory is a disk of its own, run all lines again with that directory in place of the `/` after both `find`. If `jan` has files of his own in `/var/www`, change these yourself.
