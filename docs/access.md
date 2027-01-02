# Signing in and access

The panel has two locks: your own password, and a code from your authenticator app. A [passkey](#passkeys) can take the place of both. You can put a third lock in front, see [A password in front of the panel](#a-password-in-front-of-the-panel).

## Signing in

1. Open the address of the panel, such as `https://panel.example.com/`.
2. Enter your login, your password and the code that the app shows now, and choose **Sign in**.

A session ends after one hour in which you do nothing, and after 12 hours in any case. To end it yourself, choose your name at the top of any page, and then **Sign out**.

## Authentication codes

The panel asks for a new code before it destroys something, or gives somebody access that lasts, for example before it deletes a site or adds an SSH key. So nobody can do that at a computer that you have left open.

Each code works once. If you have just used one to sign in, wait up to 30 seconds until the app shows the next one. If no code is accepted, look at the clock of your phone: it has to be right.

In place of a code from the app, you can enter one of your ten recovery codes. Each of them works once, too. If you have a [passkey](#passkeys), you need no code: choose **Confirm with a passkey** below the field.

### New recovery codes

The page **Account** says how many recovery codes you have left, and warns when there are three or fewer. Only root can give you ten new ones, together with everything else that lets you in. So have your authenticator app at hand, and do this before the last one is used:

1. Run this on the server, with your login:

   ```sh
   sudo simple-panel user reset LOGIN
   ```

2. Open the link that it prints, choose a password, add the panel to your app again, and save the codes.
3. Delete the previous entry in your app. If you had [passkeys](#passkeys), add them again: they are gone, and your sessions have ended.

## Passkeys

With a passkey you sign in by your fingerprint, your face or the PIN of your device, in place of login, password and code. It is kept by your device, your password manager or a security key. A page that only looks like the panel can do nothing with it.

1. Sign in, and open the page **Account**.
2. Choose **Add a passkey** below your passkeys. Enter a name by which you know it again, such as `iPhone`, your password and a new code, and choose the button **Add a passkey**.
3. Choose **Create the passkey**, and do what the browser asks for.

From then on, the page for the sign-in has the button **Sign in with a passkey**. If there is a [password in front of the panel](#a-password-in-front-of-the-panel), the browser still asks for that first.

Wherever the panel asks for a code, there is also the button **Confirm with a passkey**. It confirms exactly what the page says, with what you have entered there, and nothing else. You have five minutes for that. If the page does not say yet what happens, that comes first, and you choose the button once more. A new password for your account needs the present one as well. Only a new passkey takes no other passkey for its confirmation, see below.

Your password, the codes and the recovery codes go on working, so keep them: they are the way in if the passkey is lost.

A new passkey always takes the password and a code, and never another passkey, because it is a way in that stays: nobody can add one of his own at a computer that you have left open.

Passkeys need three things:

- **The domain of the panel.** They do not work at the IP address, nor at another port than 443 that something in front of the server passes on, and each one only works at the domain at which it was made. If you [give the panel another domain](#another-domain), sign in there with your password and a code, add new passkeys and remove the old ones.
- **A certificate that the browser trusts.** If the browser warns of the certificate, wait until the panel has one from Let's Encrypt.
- **JavaScript** and a recent browser.

Whoever can unlock what keeps your passkey can sign in as you. A passkey in a password manager is on all its devices, and in the list the panel says **On several devices** for it. An account can have 20.

To take one away, choose **Remove** on the page **Account** and confirm it with a code or a passkey. That also signs out whoever has signed in with it somewhere else. Then delete the passkey in your password manager as well, or it goes on offering it.

If the panel says that a passkey has not counted up, somebody may have a copy of it. Some security keys count what they sign, and the panel remembers the last number. This time the number was not higher, so the last signature may have come from another key. The list on the page **Account** then says **There may be a copy**. Remove the passkey, and make another one with another key.

### A lost device

If a device with one of your passkeys is lost or stolen, do this at once, from another one:

1. Sign in with your password and a code, or with a recovery code if the app is gone as well.
2. On the page **Account**, remove the passkey of the device. If it is one of your password manager, block the device there first: the passkey is on your other devices, too.
3. Change your password on the same page. That signs out the sessions that were opened there with a code.

### A passkey that you do not know

Somebody was signed in as you, and had your password and a code.

1. Have root run `sudo simple-panel user reset LOGIN` on the server, open the link at once and go through to the end. Only then are all passkeys of the account and all its sessions gone, and you get a new password, a new secret for the app and new recovery codes. Changing only the password leaves the passkeys.
2. Look into the audit log on the page **Server** for `passkey.add`, and for `with the passkey` and its name: that is what was done with it, and from which address.
3. If there is a [password in front of the panel](#a-password-in-front-of-the-panel), change it as well.

If you bring back a backup of the panel itself, passkeys that were removed after it are there again. Look at the list then.

## Your account

The page **Account**, behind your name at the top, says how many recovery codes you have left and how many other sessions of yours are open, for example on another computer. It changes your password, has your passkeys and lists all accounts. Everybody in this list can do everything in the panel.

To change the password, choose **Change** beside it. Your other sessions are signed out then, and your passkeys stay.

The panel is in English, Brazilian and European Portuguese, Czech, Dutch, French, German, Italian, Polish, Spanish, Turkish and Ukrainian: in the one that your browser asks for, and in English if it asks for none of them. Its documentation is in English and Polish, and in the other languages you get the English pages. To always have the same one with your account, choose **Change** beside **Language**. The page for the sign-in goes by the browser in any case, and logs of jobs, mails and some messages of the server are always in English.

A new password also ends a copy of the session that you are in. A browser that was closed without signing out counts as another session for up to an hour. If there is one that you cannot explain, somebody may have been signed in as you, who had your password and a code, or one of your passkeys. A new password ends his session but takes no passkey away, so do what [A passkey that you do not know](#a-passkey-that-you-do-not-know) says.

If the panel says that too many attempts have failed while you are signed in, and you have made none, somebody has a copy of the session that you are in. Choose **Sign out**, which ends it for him as well. Then sign in again and change the password.

Only root can add, reset or delete an account, on the server. Otherwise somebody who has taken over a session could give himself an account that stays.

```sh
sudo simple-panel user list
sudo simple-panel user add LOGIN
sudo simple-panel user delete LOGIN
```

`user add` prints a link that works once, for 30 minutes. Give it only to the person it is for. If there is a password in front of the panel, he needs that as well.

When you delete an account, its owner still knows some things: the password in front of the panel, if there is one, and passwords of databases and sites that he has seen. SSH keys that he has added stay as well. Change or delete them.

## Lost access

Run these commands on the server, in an SSH session as its administrator.

- **The password in front of the panel is lost, or its user name.** This command has the server ask for none any more. Then sign in as always, and [set a new one](#a-password-in-front-of-the-panel):

  ```sh
  sudo simple-panel access off
  ```

- **Your own password is lost, or the app together with the recovery codes.** This prints a link with which you choose a new password and set up the app again. Once you have used it, the passkeys of the account are gone, too:

  ```sh
  sudo simple-panel user reset LOGIN
  ```

- **Only the phone is lost.** Sign in with a recovery code. If the phone had a passkey, [remove it](#a-lost-device). To connect another phone, run the command above, which also gives you new recovery codes.
- **The domain of the panel leads nowhere any more.** Open the [address of the server](#where-the-panel-answers) instead, such as `https://192.0.2.7/`. A passkey does not work there, your password with a code does.
- **The browser refuses the domain because of its certificate,** without a way to go on. First run `sudo simple-panel setup`, which renews the certificate or says what is in the way. Only if it says that the certificate cannot be renewed, open the address of the server as above, and accept the warning there. If nothing is wrong with the certificate, somebody may stand between you and the server: do not sign in from this network.
- **The browser shows "403 Forbidden".** Only some addresses can reach the panel, and yours has changed. This lets everybody reach the sign-in again, and you can then [allow the new address](#letting-only-some-addresses-in):

  ```sh
  sudo simple-panel access allow --any
  ```

- **The panel wants you to wait after wrong passwords.** After five wrong ones, nobody can sign in with a password for 15 minutes, neither from your address nor from anywhere to your account. A browser with which you have signed in during the last 90 days and since your last new password has five attempts of its own, and a [passkey](#passkeys) goes on working.
- **SSH does not answer after wrong passwords.** After five failed logins within ten minutes, it cannot be reached from your address for an hour. The websites and the panel can. Wait, or log in over SSH from another network, for example over your phone. The first command lists the blocked addresses, and the second one ends that for yours:

  ```sh
  sudo fail2ban-client banned
  sudo fail2ban-client unban ADDRESS
  ```

- **SSH does not answer from a new address.** Perhaps only some addresses can reach it. The panel can still be reached: change [who reaches SSH](firewall.md#who-reaches-ssh) there.
- **The panel says that too many attempts have failed, but you have made none.** Somebody else guesses passwords for your login, and nobody can sign in to it with a password for 15 minutes, which he can repeat. That does not count for a browser with which you have signed in during the last 90 days and since your last new password, and not for a [passkey](#passkeys). If you have neither, for example on a new device, run `sudo simple-panel user reset LOGIN` on the server: the browser in which you open that link is known at once. A [password in front of the panel](#a-password-in-front-of-the-panel) ends it for good, or another one if he knows the present one, and so does [letting only some addresses in](#letting-only-some-addresses-in).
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

It only counts at the console of your provider, once SSH accepts no passwords. As long as you can log in, this sets a new one for you:

```sh
sudo passwd "$USER"
```

### A lost key

1. On your computer, make a new pair of keys with `ssh-keygen -t ed25519`.
2. Open the console of the server at your provider, and log in as the administrator with the emergency password. If you do not have it, use what your provider offers to set a password for root or to start a rescue system. As root, `passwd NAME` then sets a new one for the administrator, whose name goes in the place of `NAME`.
3. If the console can paste, add the new public key as above, and go on with step 5.
4. If it cannot, let the panel bring the key to the server. Add it to any site on the tab **SSH**, with the name `newkey`. Then type this at the console, which copies it from there:

   ```sh
   sudo grep -rh ' newkey$' /etc/ssh/authorized_keys.d >> ~/.ssh/authorized_keys
   ```

   Delete the key of the site afterwards, if you do not need it there.
5. Log in over SSH with the new key. Then delete the line of the lost one from `~/.ssh/authorized_keys`, so that nobody who finds it can use it, and delete it on the tab **SSH** of your sites as well.

## A password in front of the panel

A new server shows the sign-in to everybody who can reach the panel. You can have nginx ask for a user name and a password before that. Then nobody sees anything of the panel without them, and a mistake in the sign-in itself could only be used by somebody who knows them. They are the same for all accounts.

1. Open the page **Server**, and choose **Change** beside **Password in front of the panel**.
2. Enter a user name that is hard to guess, a password of at least 12 characters and a code, and choose **Ask for a password**. Save both in your password manager: the password cannot be shown later.
3. The browser asks for them within seconds. Reload the pages of the panel that are open elsewhere, or they go on sending what they had.

To change them, do the same again. If you leave **New password** empty, the present one stays. To take the password away, choose **Remove the password** there. The list of [addresses that are not asked for it](#addresses-that-are-not-asked-for-it) goes with it. On the server, `sudo simple-panel access off` does the same, also if nobody knows the password any more.

### Addresses that are not asked for it

If you often come from the same addresses, for example at home and in the office, enter them under **These addresses are not asked for it**, in the same form. From there you get straight to the sign-in of the panel, and everybody else is asked for the password in front of it first. Your own password and the code are asked for everywhere.

- You can enter several addresses and ranges, such as `192.0.2.7`, `198.51.100.0/24` or `2001:db8:1:2::/64`. The form says which one you are using. For IPv6 that is the range of your connection, because the rest of the address changes.
- Whoever shares an address with you is not asked either. Do not enter those of public networks.
- If you add an address later, the form says so before it takes your code.

This list has nothing to do with `sudo simple-panel access allow`, which lets only some addresses reach the panel at all.

If the name of the panel is at Cloudflare, leave its proxy off ("DNS only"): the panel only sees the addresses of Cloudflare behind it, so neither works, and the wrong passwords of strangers can block you.

If you always come from the same addresses, let only those in, as the next part says. That keeps strangers out better than another password, and you can have both.

## Letting only some addresses in

If you always come from the same addresses, nobody else has to reach the panel. Give all of them in one command, because it replaces the list from before:

```sh
sudo simple-panel access allow 192.0.2.7 2001:db8::/32
```

Everybody else gets an error, before anything is asked for. This lets everybody in again:

```sh
sudo simple-panel access allow --any
```

## Where the panel answers

The panel has port 443, like the websites. It answers in two places:

- **At its domain,** such as `https://panel.example.com/`. No site can have this name.
- **At the address of the server,** such as `https://192.0.2.7/`. So you still get in when something is wrong with the DNS. The browser warns there, because the certificate is not for the address.

Once a browser has opened the domain with a certificate that it trusts, it goes there only over `https` for 30 days, and lets nobody past a warning. If the certificate has expired, [Lost access](#lost-access) says what to do. This counts for every port of the domain: a program of your own there without `https`, such as `http://panel.example.com:8080`, needs another name, or you open it at the address of the server.

It does not answer the server itself, neither a site on it nor a tunnel over SSH. So somebody who has broken into a site cannot try the sign-in from inside, not even if [only some addresses](#letting-only-some-addresses-in) can reach the panel. That does not hold if the [public address of the server is at your provider](security.md#what-remains): do not let that address in then.

## Another domain

```sh
sudo simple-panel domain panel.example.com
```

This gives the panel another domain. If it leads to this server, the panel gets a certificate from Let's Encrypt for it. The panel also goes on answering at the [address of the server](#where-the-panel-answers). [Passkeys](#passkeys) that were made at another domain do not work at the new one.

## Commands on the server

Most things happen in the browser. New accounts, which addresses can reach the panel, SSH of the server itself, the mails about problems, and where backups are and how long they are kept are only in the hands of root:

| Command | What it does |
|---|---|
| `sudo simple-panel setup` | goes through the setup again and repairs the server |
| `sudo simple-panel status` | says what needs attention, see [Status on the command line](status.md) |
| `sudo simple-panel ssh confirm` | turns off SSH logins with a password, and as root unless root is the administrator |
| `sudo simple-panel domain NAME` | gives the panel another domain |
| `sudo simple-panel access off` | takes the [password in front of the panel](#a-password-in-front-of-the-panel) away, for example if it is lost |
| `sudo simple-panel access allow ADDRESS` | lets only these addresses reach the panel; `--any` ends that |
| `sudo simple-panel user add LOGIN` | prints a link for a new account; also `reset`, `delete` and `list` |
| `sudo simple-panel site delete DOMAIN` | deletes a site after a last backup, once you have entered its name; `--yes` for scripts |
| `sudo simple-panel site reload DOMAIN` | has PHP and the programs of a site use its new files, see [Deployments](deployment.md#why-the-reload-comes-last) |
| `sudo simple-panel program list DOMAIN` | shows the [programs](programs.md) of a site; also `stop`, `start` and `restart` with the domain and the name of one |
| `sudo simple-panel nginx reload` | tests the configuration of nginx, also [your own directives](own-settings.md), and has nginx use it |
| `sudo simple-panel telemetry` | says whether PHP may report its version; `allow` and `block` change that, see [below](#what-php-reports) |
| `sudo simple-panel notify ...` | `setup`, `show`, `test` and `off`, see [Notifications by mail](notifications.md) |
| `sudo simple-panel backup ...` | `setup`, `forget-remote`, `run`, `list`, `restore`, `retention`, `limit` and `unlock`, see [Backups](backups.md) |
| `sudo simple-panel version` | shows the version of the panel |

## What PHP reports

The PHP of [packages.sury.org](https://packages.sury.org/php/) reports its version to the author of these packages at every start, for each site by itself. The report is a small, encrypted DNS query with the name and version of the package and the time. The answer can bring a warning about a security hole, which PHP writes to the system log. That can be useful, and it helps the author, whose work all sites here build on. But PHP does not ask, and has no setting for it, so the panel leaves the decision to you.

Until you allow it, one line in `/etc/hosts` keeps these reports on the server. It is there before the first PHP is installed. PHP works in the same way without an answer, and its updates do not depend on it.

```sh
sudo simple-panel telemetry
sudo simple-panel telemetry allow
sudo simple-panel telemetry block
```

The first command says how it is, the second one allows the reports, and the third one ends that. PHP takes a change up at its next start or reload. To have that at once, run `simple-panel site reload` in an SSH session of each site, or restart its PHP on the page **Server** under **Services**.

- **Some providers write `/etc/hosts` again at every start of the server.** The panel puts the line back when it starts, a few minutes later and then every six hours. PHP that starts before that can send a report.
- **If you have a line of your own for `telemetry.sury.org`,** it stays as it is and decides, and the panel adds none.
- **If you run a DNS server of your own on this server,** and it answers at `127.0.0.1`, it gets the reports and can pass them on. Have it refuse the name `telemetry.sury.org` and everything below it.
- **If `/etc/hosts` is a link or a mount, or cannot be changed,** the panel leaves it alone and says so. You can add the line yourself.
- **A new server begins with the line,** also after a [recovery](recovery.md#after-a-recovery). If you had allowed the reports, allow them there again.
- **Without the panel:** the line stays when you remove the package `simple-panel`. If you purge it, the line goes too. If you had allowed the reports, that is remembered in `/etc/simple-panel` in both cases.
