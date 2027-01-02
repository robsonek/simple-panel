# SimplePanel

A small hosting control panel for **Debian 13**. It turns a clean server into one that hosts PHP sites, static sites and reverse proxies, each of them isolated from the others, and that you manage in the browser.

**[Try the demo in your browser](https://robsonek.github.io/simple-panel/docs/demo/index.html)** · [Documentation](https://robsonek.github.io/simple-panel/docs/) · [Installation](#installation)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/dashboard-dark.png">
  <img alt="The dashboard of SimplePanel" src="docs/images/dashboard-light.png">
</picture>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/site-dark.png">
  <img alt="The page of a site, with the state of its PHP, certificate, databases, network and backups" src="docs/images/site-light.png">
</picture>

## What it does

- **Sites:** PHP (with settings that suit WordPress or Laravel), static files or a reverse proxy, with aliases, redirects, HTTP/3, a password for visitors, blocked addresses, and a switch that lets only Cloudflare connect.
- **Network:** a new site reaches the internet, its databases and the websites here, and nothing else on the server or in your private network until you allow it.
- **PHP:** versions 7.4 and 8.0 to 8.6 side by side, one chosen for each site, with its own limits. The panel says until when PHP itself supports each of them.
- **Deployments** without an interruption, for example with Deployer: a site reloads its own PHP, and lets running requests end.
- **Certificates:** from Let's Encrypt, ordered and renewed automatically, or your own.
- **Databases:** in MariaDB and in PostgreSQL, each with a user of its own. Both are installed only once a site needs them, and each site has a PostgreSQL of its own, apart from all others. You reach the databases from elsewhere through SSH, or directly from the addresses that you choose.
- **Redis:** one or two for each site, for its cache and for its queue and sessions, which no other site reaches.
- **Programs that run all the time,** such as Laravel Horizon or a queue worker: they survive crashes and restarts, get the new code after a deployment, which can also pause them, and finish their job first.
- **Cron jobs** with their last output, **SSH and SFTP** for each site, with keys and never with a password, and **logs** of nginx, PHP and cron.
- **Backups:** encrypted, every day, on the server and, once you have added a place, at S3 or SFTP. You can keep one of each week and month for longer. You restore a site, only its files or only its databases, or all sites on a new server.
- **Disk space:** what each site and the backups take, and a warning before a disk is full.
- **Mails when something needs you,** through any mail provider, with reminders as long as it lasts, and one more when it is over.
- **Signing in** with a password and a code, or with a passkey: your fingerprint, your face or the PIN of your device. If you like, only some addresses reach the panel, or nginx asks for another password first.
- **Firewall:** you open a port to everybody or only to the addresses that you choose, and choose who reaches SSH in the same way.
- **The server:** services, pending updates, a restart, and an audit log of who has done what.

Packages come from the projects themselves: PHP from [packages.sury.org](https://packages.sury.org/php/), nginx from [nginx.org](https://nginx.org), MariaDB from [mariadb.org](https://mariadb.org), PostgreSQL from [postgresql.org](https://www.postgresql.org) and Redis from [packages.redis.io](https://packages.redis.io) once a site wants them, the rest from Debian. Updates are installed by themselves every day, also those of the panel, and a security update of the others does not wait for a new version of it.

It does **not** do mail, DNS, a file manager, phpMyAdmin or accounts for customers. Everybody who can sign in to the panel is an administrator of the whole panel. The panel is in English, Brazilian and European Portuguese, Czech, Dutch, French, German, Italian, Polish, Spanish, Turkish and Ukrainian, and its documentation in English and Polish.

## Installation

You need a fresh Debian 13 on a virtual or physical machine and not in a container, amd64 or arm64, with at least 2 GB of memory. Run this there as the first command, as root:

```sh
apt update && apt install -y curl && curl -fsSL https://robsonek.github.io/simple-panel/install.sh | bash
```

Or as another user who can use `sudo`:

```sh
sudo apt update && sudo apt install -y curl && curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash
```

It asks for a domain for the panel, if you have one, and, if you cannot log in with a key yet, for your public SSH key. At the end it shows the address of the panel, a link with which you create your account, and the recovery key of the backups. Save all of it at once. [Installation](https://robsonek.github.io/simple-panel/docs/installation.html) has the two steps that make the server safe afterwards.

## Documentation

**https://robsonek.github.io/simple-panel/docs/** has everything from the installation to the [recovery](https://robsonek.github.io/simple-panel/docs/recovery.html) of a lost server. The panel shows the same pages for the version that is installed. Their sources are in [docs/](docs/README.md).

## Security

The panel is made to be reached from the internet. A process without any rights answers the browser, and can only ask a second one for operations from a fixed list. Each site has its own user, its own PHP process and its own sandbox. [Security](https://robsonek.github.io/simple-panel/docs/security.html) says what else protects the server, and what remains.

The project is young. Many reviews and tests on real Debian machines have gone into it, but no independent security audit yet. Until version 1.0, a new version can need a step by hand or a new installation. Its [release notes](https://github.com/robsonek/simple-panel/releases) say so then.

To report a security problem, use [a private report](https://github.com/robsonek/simple-panel/security/advisories/new) and not a public issue. [What to write there](SECURITY.md) helps it along. For everything else, [open an issue](https://github.com/robsonek/simple-panel/issues).

## Building it yourself

You need Go and, for the tests, `shellcheck`. There is no npm and no build of a frontend.

```sh
make check             # formatting, linters, tests and known vulnerabilities
make deb ARCH=amd64    # dist/simple-panel_VERSION_amd64.deb
make docs              # the documentation as a site, with a demo of the panel, in dist/docs
```

Copy the package to a clean Debian 13, then run:

```sh
sudo apt install ./simple-panel_VERSION_amd64.deb
sudo simple-panel setup
```

Such an installation gets updates of everything except the panel itself: for a new version, build and install the package again.

[Contributing](CONTRIBUTING.md) says how to report a mistake, how to propose a change, and how to run the tests that change a whole server. For developers, there are also [the architecture and the rules of the code](AGENTS.md), [how a release is published](docs/releasing.md) and [how the panel is translated](docs/translating.md).

## License

[MIT](LICENSE)
