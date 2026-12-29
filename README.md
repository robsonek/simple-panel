# simple-panel

A small hosting control panel for **Debian 13**. It turns a clean server into one that hosts PHP sites, static sites and reverse proxies, each of them isolated from the others, and that you manage in the browser.

**[Try the demo in your browser](https://robsonek.github.io/simple-panel/docs/demo/index.html)** · [Documentation](https://robsonek.github.io/simple-panel/docs/) · [Installation](#installation)

![The dashboard of SimplePanel](docs/images/dashboard.png)

![The page of a site, with the state of its PHP, certificate, databases, network and backups](docs/images/site.png)

## What it does

- **Sites:** PHP (with settings that suit WordPress or Laravel), static files or a reverse proxy, with aliases, redirects, HTTP/3, a password for visitors, blocked addresses, and a switch that lets only Cloudflare connect.
- **Network:** a new site reaches the internet, its databases and the websites here, and nothing else on the server or in your private network until you allow it.
- **PHP:** several versions side by side, one chosen for each site, with its own limits.
- **Deployments** without an interruption, for example with Deployer: a site reloads its own PHP, and lets running requests end.
- **Certificates:** from Let's Encrypt, ordered and renewed automatically, or your own.
- **Databases:** MariaDB, with databases and users that belong to a site.
- **Redis:** one or two for each site, for its cache and for its queue and sessions, which no other site reaches.
- **Programs that run all the time,** such as Laravel Horizon or a queue worker: they survive crashes and restarts, get the new code after a deployment, which can also pause them, and finish their job first.
- **Cron jobs** with their last output, **SSH and SFTP** for each site, with keys and never with a password, and **logs** of nginx, PHP and cron.
- **Backups:** encrypted, every day, on the server and at S3 or SFTP, and one of each week and month for longer if you like. You restore a site, only its files or only its databases, or all sites on a new server.
- **Disk space:** what each site and the backups take, and a warning before a disk is full.
- **Mails when something needs you,** through any mail provider, and one more when it is over.
- **Signing in** with a password and a code, or with a passkey: your fingerprint, your face or the PIN of your device.
- **Firewall**, services, pending updates, a restart of the server, and an audit log of who has done what.

Packages come from the projects themselves: PHP from [Sury](https://deb.sury.org), nginx from [nginx.org](https://nginx.org), MariaDB from [mariadb.org](https://mariadb.org), Redis from [packages.redis.io](https://packages.redis.io) once a site wants it, the rest from Debian. Security updates are installed automatically and do not wait for a release of the panel.

It does **not** do mail, DNS, a file manager, phpMyAdmin or accounts for customers. Everybody who can log in to the panel is an administrator of the whole server. The panel is in English, Brazilian Portuguese, French, German, Italian, Polish and Spanish, and its documentation in English and Polish.

## Installation

You need a clean Debian 13 on a virtual or physical machine, amd64 or arm64, with at least 2 GB of memory, and your public SSH key. Run this on the server:

```sh
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash
```

If you are root there, `| bash` is enough, and a small Debian needs `apt install curl` first. It asks for a domain for the panel, if you have one, an e-mail address for Let's Encrypt and your key. At the end it shows what you need to log in, and the recovery key of the backups. Save all of it at once, because it is not shown again. [Installation](https://robsonek.github.io/simple-panel/docs/installation.html) has the details, and the two steps that make the server safe afterwards.

## Documentation

**https://robsonek.github.io/simple-panel/docs/** has everything from the installation to the [recovery](https://robsonek.github.io/simple-panel/docs/recovery.html) of a lost server. The panel shows the same pages for the version that is installed. Their sources are in [docs/](docs/README.md).

## Security

The panel is made to be reached from the internet. A process without any rights answers the browser, and can only ask a second one for operations from a fixed list. Each site has its own user, its own PHP process and its own sandbox. [Security](https://robsonek.github.io/simple-panel/docs/security.html) says what else protects the server, and what remains.

The project is young. Many reviews and tests on real Debian machines have gone into it, but no independent security audit yet.

To report a security problem, use [a private report](https://github.com/robsonek/simple-panel/security/advisories/new) and not a public issue. [What to write there](SECURITY.md) helps it along. For everything else, [open an issue](https://github.com/robsonek/simple-panel/issues).

## Building it yourself

You need Go and, for the tests, `shellcheck`. There is no npm and no build of a frontend.

```sh
make check             # formatting, tests and known vulnerabilities, the same as in CI
make deb ARCH=amd64    # dist/simple-panel_VERSION_amd64.deb
make docs              # the documentation as a site, in dist/docs
```

Copy the package to a clean Debian 13, then run:

```sh
sudo apt install ./simple-panel_VERSION_amd64.deb
sudo simple-panel setup
```

Such an installation gets updates of everything except the panel itself: for a new version, build and install the package again.

Tests that change a whole server run in disposable virtual machines with [Lima](https://lima-vm.io) (`make vm-base vm-base-web`, then `make vm-test RUN=TestName`). The machines have the processor of your computer: arm64 on a Mac, amd64 or arm64 (not tried) on Linux. On Linux, Lima needs QEMU and KVM: on Debian the packages `qemu-system-x86` (`qemu-system-arm` on arm64), `qemu-utils` and `ovmf` (`qemu-efi-aarch64`), and your user in the group `kvm`.

All of these tests run at GitHub with `gh workflow run vm.yml`, or in a fork by a push to a branch `vm/NAME`. It takes about half an hour.

Before a release, run `make vm-release-security JOBS=2`. It needs Lima, Docker and GnuPG, and tests a fresh installation, the isolation of sites, the privileges of services, recovery on another machine, and the upgrade from the newest release. The release script runs it again before it signs. See [the release checks](docs/releasing.md#security-checks-before-signing).

The other lists go deeper into one subject each, and nothing runs them for you. Run `make vm-security JOBS=2` to check the agent's socket, site isolation, resource limits and the effects of a crash or restore on another site. This also checks reusing a domain after deletion and MariaDB grants after a restore. It uses the same Lima bases as `make vm-test`.

Run `make vm-panel-security JOBS=2` to check installation and upgrades, firewall rules across a reboot, sign-in through nginx, account recovery and certificate renewal for the panel and sites. This also needs Docker and GnuPG. It uses temporary signing keys, a local package repository and a test certificate authority.

Run `make vm-data-security JOBS=2` to check interrupted restores, S3 failures, database locks, network rules after a reboot and changes in the panel, TLS key permissions, backup notifications and log rotation. The tests use local S3, SMTP and certificate services in disposable machines.

[Contributing](CONTRIBUTING.md) says how to report a mistake and how to propose a change. For developers, there are also [the architecture and the rules of the code](CLAUDE.md), [how a release is published](docs/releasing.md) and [how the panel is translated](docs/translating.md).

## License

[MIT](LICENSE). The small programs for the kernel in `internal/agent/ports_linux.go`, which keep sites from ports and sockets, may also be used under the [GNU General Public License, version 2](https://www.gnu.org/licenses/old-licenses/gpl-2.0.html).
