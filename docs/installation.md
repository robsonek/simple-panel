# Installation

The installation takes some minutes. At its end you have the address of the panel, and a link with which you create your account.

## What you need

- **A clean Debian 13,** on a virtual or physical machine, amd64 or arm64, with at least 2 GB of memory. It does not work in a container, and the setup refuses a server on which a web server, a database or another panel is installed already.
- **A login over SSH,** as root or with `sudo`.
- **Your public SSH key.** It is the line in a file such as `~/.ssh/id_ed25519.pub` on your computer. If you have none, `ssh-keygen -t ed25519` makes one there.
- **Room for the sites,** on the disk with `/var/www`. If that is another disk, mount it there: the panel does not accept a link in the place of `/var/www`. If you mount only a directory of a disk there, put that directory into one that only root can enter (`chmod 700`), because sites could get to each other through its other path.
- **A domain for the panel,** if you have one, whose DNS leads to the server. It is only for the panel and can never be a site, so take a name such as `panel.example.com` and not `example.com`. Without a domain, the panel answers at the IP address of the server, with a certificate of its own that browsers warn about.

If your provider has a firewall of its own, open the ports 22, 80, 443 and 8443 there for TCP, and 443 for UDP as well if you want HTTP/3.

## Installing

If you are logged in as root, run this on the server:

```sh
apt update && apt install -y curl
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | bash
```

If you have another user who can use `sudo`, run this:

```sh
sudo apt update && sudo apt install -y curl
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash
```

The first line installs `curl`, which a small Debian does not have. If the server says that `sudo` is not found, become root with `su -`, and take the commands for root.

It asks for the domain of the panel, an e-mail address for Let's Encrypt and your public SSH key. Then it installs the web server, PHP, the database, the firewall and everything else.

**If it is interrupted, run the last command again.** It goes on and repairs what is missing.

If the setup refuses the server, the message has every reason, and says what to do about it. Only the package of the panel is on the server then.

## What to save at the end

The end of the setup shows these once. Copy all of them into your password manager before you close the window:

- the address of the panel, such as `https://panel.example.com:8443/`, with the user name and the password that the browser asks for first;
- the link for your account in the panel, which works once, for 30 minutes. If that was too short, `sudo simple-panel setup` shows a new one;
- the command with which you log in over SSH as the administrator of the server, and an emergency password for the console of your provider. There is none if you have chosen a user who had a password already: that one stays;
- the recovery key of the backups. Nobody can read a backup without it, not even you. Keep it somewhere else than on the server, because you need it when the server is gone.

## Creating your account

1. Open the link. If the browser warns about the certificate, look at the certificate in the warning, and compare its SHA-256 fingerprint with the one that the setup has shown. Go on only if they are the same.
2. The browser asks for a user name and a password. Enter those that the setup has shown.
3. Scan the QR code with an authenticator app, choose a login and a password of at least 12 characters, and enter the code that the app shows.
4. Save the ten recovery codes, which are only shown now. They let you in if you lose the app.

[Signing in and access](access.md) says how to sign in from then on.

## Two steps that make the server safe

1. Log in over SSH with your key in a new terminal, with the command that the setup has shown, and run this there:

   ```sh
   sudo simple-panel ssh confirm
   ```

   From then on, SSH accepts only keys, and root cannot log in. The command refuses to do that unless the session was opened with your key, so that you do not lock yourself out. As long as SSH accepts passwords or root, every page of the panel warns about it.

   Your key is the only way in over SSH then. [Add a second one](access.md#the-keys-of-the-administrator) now, for example of another computer.

2. Add a place for backups outside of the server. Backups on the server itself are lost together with it. You need a bucket at an S3 provider or an account on another server:

   ```sh
   sudo simple-panel backup setup
   ```

   See [A remote place on S3](backups.md#a-remote-place-on-s3) or [A remote place over SFTP](backups.md#a-remote-place-over-sftp).

## Installing from a script

Options for the setup come after `-s --`. With `--non-interactive`, it asks nothing:

```sh
curl -fsSL https://robsonek.github.io/simple-panel/install.sh | sudo bash -s -- --non-interactive --domain panel.example.com --email you@example.com --admin-key "ssh-ed25519 AAAA... you@laptop"
```

As root, leave out `sudo`. Leave out `--domain` if the panel has none. `--admin-user NAME` gives the administrator of the server another name than `admin`.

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

You do not have to believe that a package was built from the public code. From version 0.3.0 on, GitHub builds every package as well, and attests from which code. The maintainer builds the same on another computer, and signs a version only if both are the same, byte for byte.

You need [the program of GitHub](https://cli.github.com) and an account there, best on your own computer. Download the package, for `arm64` with that word in place of `amd64`, and check it:

```sh
curl -fsSLO https://robsonek.github.io/simple-panel/pool/main/s/simple-panel/simple-panel_0.3.0_amd64.deb
gh attestation verify simple-panel_0.3.0_amd64.deb --repo robsonek/simple-panel --signer-workflow robsonek/simple-panel/.github/workflows/release.yml --source-ref refs/tags/v0.3.0 --deny-self-hosted-runners
```

On a server, `apt-get download simple-panel=0.3.0` gets the same file. Do not leave out the options at the end: without them, any workflow in any branch counts.

- It proves that GitHub has built exactly this file from the code with the tag `v0.3.0` in the public repository. With `--format json`, the command also shows the commit.
- It does not prove that this code is good, or that the tag is from the maintainer: that is what the signature is for, which apt checks. It also says nothing about `install.sh`, and you have to trust GitHub.

You can also build the package yourself, and do without that trust. With Go, git and make on Linux or macOS, this gives the same files in `dist/`:

```sh
git clone --branch v0.3.0 https://github.com/robsonek/simple-panel
cd simple-panel
scripts/build-packages.sh v0.3.0
```

## Running the setup again

You can run `sudo simple-panel setup` at any time. It checks the whole server, repairs what is broken, and leaves what you have changed on purpose, which it names at its end. It is the first thing to try if something on the server is damaged.
