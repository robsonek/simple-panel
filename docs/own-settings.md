# Settings of your own

Some settings are not in the panel. You can make them on the server, in files that the panel leaves alone.

## Directives for nginx

They belong in `/etc/nginx/simple-panel.d/DOMAIN/*.conf`. The panel includes these files in the site and never changes them. The directory does not exist until you make it:

```sh
sudo mkdir -p /etc/nginx/simple-panel.d/example.com
sudo nano /etc/nginx/simple-panel.d/example.com/own.conf
sudo simple-panel nginx reload
```

The last command tests everything that nginx uses on this server, and reloads it only if that is right. A plain `sudo nginx -t` looks at another file, which this server does not use, and says nothing about yours.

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

The files are within the `server` block of the site, so a `server` block of your own is not possible there. A site that is disabled does not use them.

Backups have these files, but no command brings them back, see [After a recovery](recovery.md#after-a-recovery).

## Files that the panel writes

Do not change those, such as the ones in `/etc/simple-panel/nginx`. An update of the panel leaves such a change alone, and the panel shows it to you. But whenever you change the settings of the site in the panel, or its Redis, cron jobs or programs, that writes files of it again, and then your change is lost. For the settings, the panel names these files first and asks for a code, unless the site is disabled. Most of them begin with `# Managed by simple-panel`.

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

If you use rules of `nftables` besides the firewall of the panel, put them into a table of your own. The table `simple_panel` belongs to the panel, which writes it again whenever it is changed or gone. `flush ruleset` also removes the rules of the firewall and of fail2ban, and those do not come back by themselves: after that, run `sudo ufw reload && sudo systemctl restart fail2ban`. It also opens the sites whose [network is closed](sites.md#what-a-site-reaches) for a moment, and until the agent runs again if it does not.

Two things of your own can keep a site with a closed network from more than the panel does:

- **A program that sets the mark of connections,** such as a VPN client or a routing by rules of your own, can cut a site off from its own helpers, such as the browser that makes PDF files for it.
- **A tunnel with IPsec whose other end has a private address:** the site does not reach what goes through the tunnel.

## Programs of your own

You can install other packages with `apt`, and run services of your own. Give each service a system user of its own, with `sudo useradd --system NAME`, and let it listen at `127.0.0.1` if visitors reach it through a [reverse proxy](sites.md#a-reverse-proxy). For a person, see [Accounts for people](#accounts-for-people).

A new site does not reach such a service directly. If its application needs that, such as a search engine or a mail server, [allow its port](sites.md#an-application-that-needs-more) for this one site.

Do not install another web server, another database or another panel. A Redis that you have installed yourself goes on, but then no site can have [one of its own](redis.md).

## Accounts for people

Create an account for a person with `sudo adduser NAME`.

Every account has a number, and those from 20000 to 29999 belong to the sites. Whoever has one counts as a site: he cannot open ports, and is [kept from more than that](security.md#what-a-site-cannot-do). `adduser` takes the lowest number from 1000 on that is free, and the setup keeps `useradd` below them as well, with `UID_MAX` and `GID_MAX` in `/etc/login.defs`. So only choose none of these numbers yourself. If Debian asks what to do with that file when you upgrade it to its next version, keep yours, or run `sudo simple-panel setup` again afterwards.
