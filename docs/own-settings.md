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

Do not change those, such as the ones in `/etc/simple-panel/nginx`. An update of the panel leaves such a change alone, and the panel shows it to you. But whatever you save for the site in the panel writes its files again, and then your change is lost. Most of them say at their beginning that simple-panel manages them.

## How long wrong passwords block an address

An address is blocked for an hour after five wrong passwords within ten minutes. This file changes that:

```sh
sudo nano /etc/fail2ban/jail.local
```

For example, to block for a day whoever guesses passwords of SSH:

```ini
[sshd]
bantime = 1d
```

Then restart fail2ban on the page **Server** under **Services**.

## Rules of nftables

If you use rules of `nftables` besides the firewall of the panel, put them into a table of your own. The table `simple_panel` belongs to the panel, which writes it again whenever it is changed or gone. `flush ruleset` also removes the rules of the firewall and of fail2ban, and those do not come back by themselves: after that, run `sudo ufw reload && sudo systemctl restart fail2ban`. It also opens the sites whose [network is closed](sites.md#what-a-site-reaches) for a moment, and until the agent runs again if it does not.

Two things of your own can keep a closed site from more than the panel does:

- **A program that sets the mark of connections,** such as a VPN client or a routing by rules of your own, can cut a site off from its own helpers, such as the browser that makes PDF files for it.
- **A tunnel with IPsec whose other end has a private address:** the site does not reach what goes through the tunnel.

## Programs of your own

You can install other packages with `apt`, and run services of your own. Give each service a system user of its own, with `sudo useradd --system NAME`, and let it listen at `127.0.0.1` if visitors reach it through a [reverse proxy](sites.md#a-reverse-proxy). Do not give it a user with a number from 20000 to 29999: these are for sites, which cannot open ports and are [kept from more than that](security.md#what-a-site-cannot-do).

For a person, use `sudo adduser NAME`. **Do not use `useradd` without `--system` or `--uid`:** it takes the number after the highest one there is, which is that after your last site. Such a user cannot open ports, and as soon as the network of any site is closed, he reaches as little on this server as a closed site. `id NAME` shows the number. If it is one of these, make a new user with `adduser`.

A new site does not reach such a service directly. If its application needs that, such as a search engine or a mail server, [allow its port](sites.md#an-application-that-needs-more) for this one site.

Do not install another web server, another database or another panel. A Redis that you have installed yourself goes on, but then no site can have [one of its own](redis.md).
