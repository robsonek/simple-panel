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

If you use rules of `nftables` besides the firewall of the panel, put them into a table of your own. The table `simple_panel` belongs to the panel, which writes it again whenever it is changed or gone. `flush ruleset` also removes the rules of the firewall and of fail2ban, and those do not come back by themselves: after that, run `sudo ufw reload && sudo systemctl restart fail2ban`.

## Programs of your own

You can install other packages with `apt`, and run services of your own. Give each service a system user of its own, and let it listen at `127.0.0.1` if visitors reach it through a [reverse proxy](sites.md#a-reverse-proxy). For a system user, use `sudo useradd --system NAME`: it gets a number below 1000.

Do not install another web server, another database or another panel. A Redis that you have installed yourself goes on, but then no site can have [one of its own](redis.md).

## Accounts for people

Create an account for a person with `sudo adduser NAME`. Every account has a number, and those from 20000 to 29999 are for sites, which cannot open ports and are [kept from more than that](security.md#what-a-site-cannot-do). `adduser` takes a low number. `useradd` can take one of these, unless [a setting of the server](server.md#the-numbers-of-accounts) keeps it from that.

An account of a person that has such a number is no site for the panel: it can open ports and reach the network, no site gets its number, and nothing of it is ended when a site is deleted. For an account that is new, that can take five minutes. The page **Server** names it. Two things are different:

- An account whose name begins with `sp_`, and a process with such a number but without any account, for example in a container, count as a site and are kept from the same.
- If the account has the same number as a site, which only `useradd -o` does, the panel deletes and restores that site only once this has changed. Otherwise it would end what the person runs.

To give the account `jan` with the number 20001 the number 1500 instead, log in with another account that may use `sudo`, and look first whether 1500 is free. This has to print nothing:

```sh
getent passwd 1500; getent group 1500
```

Then change it. The first command ends everything that `jan` runs, and may say that nobody with this name is logged in. The last two find the files that belong to this number elsewhere:

```sh
sudo loginctl terminate-user jan
sudo usermod --uid 1500 jan
sudo groupmod --gid 1500 jan
sudo find / -xdev -uid 20001 -exec chown -h 1500 {} +
sudo find / -xdev -gid 20001 -exec chgrp -h 1500 {} +
```

If `/home` or another directory is a disk of its own, run the last two again with it in place of `/`.
