# Signing in and access

The panel has three locks, one behind the other: a password that the browser asks for, your own password, and a code from your authenticator app.

## Signing in

1. Open the address of the panel, such as `https://panel.example.com:8443/`.
2. The browser asks for a user name and a password. They come from the end of the setup and are the same for everybody. The user name is `panel`.
3. Enter your login, your password and the code that the app shows now, and choose **Sign in**.

A session ends after one hour in which you do nothing, and after 12 hours in any case. To end it yourself, choose your name at the top of any page, and then **Sign out**.

## Authentication codes

The panel asks for a new code before it destroys something, or gives somebody access that lasts, for example before it deletes a site or adds an SSH key. So nobody can do that at a computer that you have left open.

Each code works once. If you have just used one to sign in, wait up to 30 seconds until the app shows the next one. If no code is accepted, look at the clock of your phone: it has to be right.

In place of a code from the app, you can enter one of your ten recovery codes. Each of them works once, too.

## Your account

The page **Account**, behind your name at the top, changes your password and shows all accounts. Everybody in this list can do everything in the panel. When you change the password, your other sessions are signed out.

Only root can add, reset or delete an account, on the server. Otherwise somebody who has taken over a session could give himself an account that stays.

```sh
sudo simple-panel user list
sudo simple-panel user add LOGIN
sudo simple-panel user delete LOGIN
```

`user add` prints a link that works once, for 30 minutes. Give it only to the person it is for, together with the user name and password that the browser asks for first.

When you delete an account, its owner still knows some things: the password in front of the panel, and passwords of databases and sites that he has seen. SSH keys that he has added stay as well. Change or delete them.

## Lost access

Run these commands on the server, in an SSH session as its administrator.

- **The password that the browser asks for is lost.** This makes a new one, which everybody needs from then on:

  ```sh
  sudo simple-panel access reset
  ```

- **Your own password is lost, or the app together with the recovery codes.** This prints a link with which you choose a new password and set up the app again:

  ```sh
  sudo simple-panel user reset LOGIN
  ```

- **Only the phone is lost.** Sign in with a recovery code. To connect another phone, run the command above, which also gives you new recovery codes.
- **The browser shows "403 Forbidden", and asks for no password.** Only some addresses can reach the panel, and yours has changed. This lets everybody in to the password again, and you can then [allow the new address](#letting-only-some-addresses-in):

  ```sh
  sudo simple-panel access allow --any
  ```

- **The panel does not answer after wrong passwords.** After five wrong ones within ten minutes, it cannot be reached from your address for an hour. After five failed logins over SSH, neither SSH nor the panel can be. Wait, or log in over SSH from another network, for example over your phone. The first command lists the blocked addresses, and the second one ends that for yours:

  ```sh
  sudo fail2ban-client banned
  sudo fail2ban-client unban ADDRESS
  ```

- **SSH does not let you in, because the key is lost.** See [A lost key](#a-lost-key).

## The keys of the administrator

The panel does not manage the keys with which you log in as the administrator of the server. They are in the file `~/.ssh/authorized_keys` of this user, one in each line.

**Add a second key now,** of another computer or one that you keep in your password manager. Log in as the administrator, and run this with the public key in place of the one here:

```sh
echo 'ssh-ed25519 AAAA... me@laptop' >> ~/.ssh/authorized_keys
```

Use `>>` and not `>`, which would remove the first key. Try the new key in another terminal before you close this one.

To take a key away, delete its line with `nano ~/.ssh/authorized_keys`.

### Another emergency password

It only counts at the console of your provider, once SSH accepts no passwords. As long as you can log in, this sets a new one, for the user `admin`:

```sh
sudo passwd admin
```

### A lost key

1. On your computer, make a new pair of keys with `ssh-keygen -t ed25519`.
2. Open the console of the server at your provider, and log in as the administrator with the emergency password. If you do not have it, use what your provider offers to set a password for root or to start a rescue system. As root, `passwd admin` then sets a new one for the administrator.
3. If the console can paste, add the new public key as above, and go on with step 5.
4. If it cannot, let the panel bring the key to the server. Add it to any site on the tab **SSH**, with the name `newkey`. Then type this at the console, which copies it from there:

   ```sh
   sudo grep -rh ' newkey$' /etc/ssh/authorized_keys.d >> ~/.ssh/authorized_keys
   ```

   Delete the key of the site afterwards, if you do not need it there.
5. Log in over SSH with the new key. Then delete the line of the lost one from `~/.ssh/authorized_keys`, so that nobody who finds it can use it, and delete it on the tab **SSH** of your sites as well.

## Letting only some addresses in

If you always come from the same addresses, nobody else has to reach the panel. Give all of them in one command, because it replaces the list from before:

```sh
sudo simple-panel access allow 192.0.2.7 2001:db8::/32
```

Everybody else gets an error, before any password is asked for. This lets everybody in again:

```sh
sudo simple-panel access allow --any
```

## Another domain or e-mail address

```sh
sudo simple-panel domain panel.example.com
sudo simple-panel email you@example.com
```

The first one gives the panel another domain. If it leads to this server, the panel gets a certificate from Let's Encrypt for it. The panel also goes on answering at the IP address. The second one changes the address to which Let's Encrypt can write, which is possible on the page **Server** as well.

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
| `sudo simple-panel nginx reload` | tests the configuration of nginx, also [your own directives](own-settings.md), and has nginx use it |
| `sudo simple-panel server clock` | has a program set the clock, see [Recommendations](server.md#recommendations) |
| `sudo simple-panel server swap` | makes a file for swap |
| `sudo simple-panel server mariadb-memory SIZE` | gives MariaDB so much memory for its data, for example `1152M`, and restarts it |
| `sudo simple-panel backup ...` | `setup`, `forget-remote`, `run`, `list`, `restore`, `retention`, `limit` and `unlock`, see [Backups](backups.md) |
| `sudo simple-panel version` | shows the version of the panel |
