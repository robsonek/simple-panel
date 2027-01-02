# Installation

The installation takes some minutes. At its end you have the address of the panel, and a link with which you create your account.

## What you need

- **A fresh Debian 13,** on a virtual or physical machine, amd64 or arm64, with at least 2 GB of memory. It does not work in a container. Our command is the first one that you run there: the setup overwrites the settings that it finds.
- **Your public SSH key,** if you log in with a password so far. It is the line in a file such as `~/.ssh/id_ed25519.pub` on your computer, and `ssh-keygen -t ed25519` makes one there.
- **A domain for the panel,** if you have one, whose DNS leads to the server. No site can have it, so take `panel.example.com` and not `example.com`. Without one, the panel answers at the IP address, and browsers warn about its certificate.

If your provider has a firewall of its own, open the ports 22, 80 and 443 there for TCP, and 443 for UDP. If the sites are to be on another disk, mount it at `/var/www`.

## Installing

As root:

```sh
apt update && apt install -y curl && curl -fsSL https://robsonek.github.io/simple-panel/install.sh | bash
```

As another user who can use `sudo`:

```sh
sudo apt update && sudo apt install -y curl && curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash
```

It asks whether this is a fresh Debian 13, then for the domain, which you can leave empty, and for your public SSH key if you have none on the server yet. Whoever starts it is the administrator of the server from then on.

A database server is not installed yet. MariaDB or PostgreSQL comes with the [first database](databases.md) that needs it, and the panel asks before that.

**If it is interrupted, run the same command again.** It goes on where it was. If the server went off while packages were being installed, apt stops and names the command that repairs them: run `sudo dpkg --configure -a` first.

## What to save at the end

The end of the setup shows these once. Copy them into your password manager before you close the window:

- the address of the panel, and the link for your account, which works once, for 30 minutes. `sudo simple-panel setup` shows a new one;
- the command with which you log in over SSH, and an emergency password for the console of your provider, if you had no password before;
- the recovery key of the backups. Nobody can read a backup without it. Keep it somewhere else than on the server.

## Creating your account

1. Open the link. If the browser warns about the certificate, compare its SHA-256 fingerprint with the one that the setup has shown, and go on only if they are the same.
2. Scan the QR code with an authenticator app, choose a login and a password of at least 12 characters, and enter the code that the app shows.
3. Save the ten recovery codes, which are only shown now.

If you always come from the same addresses, [let only those reach the panel](access.md#letting-only-some-addresses-in).

## Two steps that make the server safe

1. Log in over SSH with your key in a new terminal, and turn passwords off there:

   ```sh
   sudo simple-panel ssh confirm
   ```

   It refuses if the session was not opened with your key, so you cannot lock yourself out. [Add a second key](access.md#the-keys-of-the-administrator) now, for example of another computer.

2. Add a place for backups outside of the server, [on S3](backups.md#a-remote-place-on-s3) or [over SFTP](backups.md#a-remote-place-over-sftp). Those on the server are lost together with it.

   ```sh
   sudo simple-panel backup setup
   ```

Then have the server [send you a mail](notifications.md) when something needs you.

## Installing from a script

With `--non-interactive`, nothing is asked:

```sh
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash -s -- --non-interactive --domain panel.example.com --admin-key "ssh-ed25519 AAAA... you@laptop"
```

Leave out `--domain` if the panel has none, and `--admin-key` if you can log in with a key already.

## Checking what you install

The installer adds the package repository of the panel to the server, and apt checks its signature. This is the fingerprint of the key:

```text
C9A0 4145 FE9E C04E 9A11  335A 3AFD 3454 5C1D 9B93
```

This shows the one that your server has:

```sh
gpg --show-keys --with-fingerprint /usr/share/keyrings/simple-panel-archive-keyring.asc
```

### Where a package comes from

GitHub builds every package as well, and attests from which code. The maintainer builds the same on another computer, and signs a version only if both are the same, byte for byte.

You need git, [the program of GitHub](https://cli.github.com), version 2.102.0 or newer, and an account there, best on your own computer. Run this, with the version of your server, which `simple-panel version` says there, in place of `VERSION`, and with its architecture. The site has the last three versions:

```sh
version=VERSION arch=amd64 repo=robsonek/simple-panel
package=simple-panel_${version}_$arch.deb
curl -fsSLO "https://robsonek.github.io/simple-panel/pool/main/s/simple-panel/$package"
commit=$(git ls-remote "https://github.com/$repo" "refs/tags/v$version" "refs/tags/v$version^{}" | tail -n 1 | cut -f1)
gh attestation verify "$package" --repo "$repo" --limit 1000 --signer-workflow "$repo/.github/workflows/release.yml" --source-ref "refs/tags/v$version" --source-digest "${commit:?no such tag}" --signer-digest "$commit" --deny-self-hosted-runners && echo "Built from https://github.com/$repo/tree/$commit"
```

Better than the file from the site is the one that your server gets: `apt-get download simple-panel=VERSION` puts it into the present directory, and apt checks its signature. Copy it to your computer, and leave out the line with `curl`.

This proves that a computer of GitHub has built the file from the commit that is shown. It does not prove that the code is good, or who has set the tag: for that there is the signature, which apt checks. It says nothing about `install.sh`. Do not leave out any of the options, or whatever anybody with access to the repository has had attested counts as well.

You can also build the same files yourself, with Go, git, make and bash on Linux or macOS. The last line says nothing if the package is the same:

```sh
git clone --branch "v$version" https://github.com/robsonek/simple-panel
cd simple-panel
scripts/build-packages.sh "v$version"
cmp "dist/$package" "../$package"
```

## Running the setup again

You can run `sudo simple-panel setup` at any time. It repairs what is broken, and brings the files and services of the panel back, also a service that somebody has turned off. What you have chosen in the panel stays. So do [backups that you have turned off](backups.md#if-you-want-no-backups), and passwords for SSH that you have allowed again, which it names as an error at its end. It has the SSH server read no files that somebody else has changed, and names those as well. It is the first thing to try if something on the server is damaged.
