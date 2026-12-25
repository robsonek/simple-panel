# simple-panel

A small hosting control panel for **Debian 13**. It turns a clean server into one that hosts PHP sites, static sites and reverse proxies, each of them isolated from the others, and that you manage in the browser.

![The dashboard of simple-panel](docs/images/dashboard.png)

> **Status:** version 0.1.0 is being prepared. The address of the installer below answers once it is published. Until then, you can [build it yourself](#building-it-yourself).

## What it does

- **Sites:** PHP (with settings that suit [WordPress or Laravel](docs/wordpress-and-laravel.md)), static files or a reverse proxy, with aliases, redirects, HTTP/3, a password for visitors, blocked addresses, and a switch that lets only Cloudflare connect.
- **PHP:** several versions side by side, one chosen for each site, with its own limits.
- **Certificates:** from Let's Encrypt, ordered and renewed automatically, or your own.
- **Databases:** MariaDB, with databases and users that belong to a site.
- **Cron jobs** with their last output, **SSH and SFTP** for each site, with keys and never with a password, and **logs** of nginx, PHP and cron.
- **Backups:** encrypted, every day, on the server and at S3 or SFTP. You restore a site, only its files or only its databases, or all sites on a new server.
- **Firewall**, services, pending updates, a restart of the server, and an audit log of who has done what.

Packages come from the projects themselves: PHP from [Sury](https://deb.sury.org), nginx from [nginx.org](https://nginx.org), MariaDB from [mariadb.org](https://mariadb.org), the rest from Debian. Security updates are installed automatically and do not wait for a release of the panel.

It does **not** do mail, DNS, a file manager, phpMyAdmin or accounts for customers. Everybody who can log in to the panel is an administrator of the whole server. The panel is in English only.

## Installation

You need:

- a clean Debian 13 on a virtual or physical machine, amd64 or arm64, with at least 2 GB of memory. It does not work in a container, and the setup refuses a server on which a web server, a database or another panel already runs;
- a login over SSH as root or with `sudo`, and your public SSH key;
- room for the sites on the disk with `/var/www`. If that is another disk, mount it there: the panel does not accept a link in the place of `/var/www`. If you mount only a directory of a disk there, put that directory into one that only root can enter (`chmod 700`), because sites could get to each other through its other path;
- if you have one, a domain for the panel whose DNS points to the server. It is only for the panel and can never be a site, so take a name such as `panel.example.com` and not `example.com`. Without a domain, the panel answers at the IP address with a certificate of its own.

Then run this on the server:

```sh
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash
```

It asks for the domain, an e-mail address for Let's Encrypt and your public SSH key. After some minutes it shows what you need to log in. Save it at once, because none of it is shown again:

- the address of the panel (port 8443), with the name and password that the browser asks for first,
- a link for your account in the panel, which works for 30 minutes,
- the command to log in over SSH as the administrator of the server, and an emergency password for the console of your provider,
- the recovery key of the backups. Without it, nobody can read them, not even you.

Keep all of them in your password manager, above all the recovery key: it has to be somewhere else than on the server. If your provider has a firewall of its own, open the ports 22, 80, 443 and 8443 there, and 443 also for UDP if you want HTTP/3.

Two more steps make the server safe:

1. Log in over SSH with your key in a **new** session, and run `sudo simple-panel ssh confirm`. This turns off logins with a password and as root. It only does so after it has seen that your key works.
2. Run `sudo simple-panel backup setup` to add a place for backups outside of the server.

If the installation is interrupted, run the same command again: it goes on and repairs what is missing.

## Commands on the server

Most things happen in the browser. New accounts, the password in front of the panel, SSH of the server itself, and where backups are and how long they are kept are only in the hands of root:

| Command | What it does |
|---|---|
| `sudo simple-panel setup` | goes through the setup again and repairs the server |
| `sudo simple-panel ssh confirm` | turns off SSH logins with a password and as root |
| `sudo simple-panel domain NAME` | gives the panel another domain |
| `sudo simple-panel email ADDRESS` | changes the address for Let's Encrypt |
| `sudo simple-panel access reset` | makes a new password for the door in front of the panel |
| `sudo simple-panel access allow ADDRESS` | lets only these addresses reach the panel; `--any` ends that |
| `sudo simple-panel user add LOGIN` | prints a link for a new account; also `reset`, `delete` and `list` |
| `sudo simple-panel site delete DOMAIN` | deletes a site after a last backup, once you have entered its name; `--yes` for scripts |
| `sudo simple-panel nginx reload` | tests the configuration of nginx, also your own directives, and has nginx use it |
| `sudo simple-panel backup ...` | `setup`, `forget-remote`, `run`, `list`, `restore` and `retention`, see [Backups](docs/backups.md) |

### Settings of your own

nginx directives of your own for a site belong in `/etc/nginx/simple-panel.d/DOMAIN/*.conf`. The directory does not exist until you make it. The panel includes these files in the site and never changes them:

```sh
sudo mkdir -p /etc/nginx/simple-panel.d/example.com
sudo nano /etc/nginx/simple-panel.d/example.com/own.conf
sudo simple-panel nginx reload
```

The last command tests everything that nginx uses on this server, and reloads it only if that is right. A plain `sudo nginx -t` looks at another file, which this server does not use, and says nothing about yours.

Do not change the files that the panel writes itself, such as those in `/etc/simple-panel/nginx`. An update of the panel leaves such a change alone, and the panel shows it to you. But whatever you save for the site in the panel writes its files again, and then your change is lost.

## Security

The panel is made to be reached from the internet, without a VPN.

- **Three locks:** a random password asked for by nginx, then your password, then a code from an authenticator app. Whatever gives lasting access or destroys something asks for a new code each time.
- **Two processes:** the one that answers the browser has no rights on the server. It can only ask a second one, which runs as root, for an operation from a fixed list. There is no operation such as "run this command" or "write this file".
- **Isolated sites:** each site has its own user, its own PHP process and its own sandbox for PHP, cron jobs and SSH.
- **No sandbox in the sandbox:** a program that builds a sandbox of its own does not work as a site, for example Chrome without `--no-sandbox` or containers without root, and neither do programs of 32 bits.
- **Careful changes:** configuration is tested before it is used, and the previous one comes back if something fails. Upgrades leave files alone that you have changed by hand, and the panel shows them to you.

What remains: somebody who takes over the web process of the panel cannot become root, but can change and delete sites. It cannot delete a backup, but the backups of a site that was deleted expire after two weeks, unless you chose another time. Only a remote place that refuses deletions helps against somebody who is root; [Backups](docs/backups.md) explains how to set one up.

The project is young. Many reviews and tests on real Debian machines have gone into it, but no independent security audit yet.

To report a security problem, use [a private report](https://github.com/robsonek/simple-panel/security/advisories/new) and not a public issue. For everything else, [open an issue](https://github.com/robsonek/simple-panel/issues).

## Building it yourself

You need Go and, for the tests, `shellcheck`. There is no npm and no build of a frontend.

```sh
make check             # formatting, tests and known vulnerabilities, the same as in CI
make deb ARCH=amd64    # dist/simple-panel_VERSION_amd64.deb
```

Copy the package to a clean Debian 13, then run:

```sh
sudo apt install ./simple-panel_VERSION_amd64.deb
sudo simple-panel setup
```

Such an installation gets updates of everything except the panel itself: for a new version, build and install the package again.

Tests that change a whole server run in disposable virtual machines with [Lima](https://lima-vm.io) (`make vm-base vm-base-web`, then `make vm-test RUN=TestName`).

## Documentation

- [WordPress and Laravel](docs/wordpress-and-laravel.md), from an empty site to one that works
- [Backups and recovery](docs/backups.md)
- [PHP without Sury](docs/php-without-sury.md), if that ever stops working
- [Publishing a release](docs/releasing.md)
- [Architecture and rules of the code](CLAUDE.md)
- [Design](docs/superpowers/specs/2026-12-22-simple-panel-design.md) (in Polish)

## License

[MIT](LICENSE)
