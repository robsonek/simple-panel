# Notifications by mail

The **Dashboard** knows what needs you, but only if you look. With one command, the server also sends you a mail when something is wrong, and another one when that is over.

## Setting them up

You need a mailbox at any mail provider, and what programs need to send mails with it: the name of its mail server (SMTP), a user and a password. The provider lists that in its help, often as "SMTP" or "settings for mail programs". Many want a password of its own for each program, an "app password", and refuse the one with which you sign in on their website.

Run on the server:

```sh
sudo simple-panel notify setup
```

It asks for all of that and for your address, and then sends a test mail. If the mail server does not take it, the command says why, and nothing is saved. Look for the test mail among the spam as well.

Let the mails go to a mailbox that does not depend on this server. If its domain is hosted here, a mail about a broken server may not reach you.

### From a script

The password comes from a file or from the standard input, never as an argument, because every user of the server can see those:

```sh
echo "$PASSWORD" | sudo simple-panel notify setup --non-interactive \
  --smtp-host smtp.example.com --smtp-user panel@example.com --password-file - --to you@example.com
```

The port is 587 unless you give another one with `--smtp-port`. The mails are from the user of the mail server; if that is no address, or if they are to come from another one, add `--from`.

## What you get

A mail names what is new, in the same words as the dashboard, with the command that helps if there is one. Below that is what is over, and what is still there from an earlier mail.

- **Urgent problems come after five to ten minutes,** such as MariaDB that does not run. These are the red ones on the dashboard. Something that lasts only a moment, as when an update restarts a service, makes no mail.
- **Warnings come after half an hour.** These are the yellow ones, such as an update for which the server has to be restarted.
- **What is over comes after a quarter of an hour** without the problem.
- **Each problem comes once,** and once more if it gets worse. There are no reminders.
- **What comes at the same time is in one mail,** and there are at most 20 mails within a day. What is too much waits, and comes later if it is still there. The last mail before that says so.
- **What comes and goes makes few mails:** at most four a day for the same thing, and so does everything about the same site. All sites together make at most twelve. So a site that somebody has broken into cannot keep the mails about the server from you. What is new about it is in the next mail that goes out for another reason.

What could not be looked at counts neither as a problem nor as solved. If something cannot be found out for six hours, that is a mail of its own.

A backup of a single site that has failed is in the mails as well. If the site has no recent backup in any place, that is urgent, see [When a backup fails](backups.md#when-a-backup-fails).

A cron job that has failed is not on the dashboard, and so not in a mail either. The pages of the site show that, and so does [`simple-panel status`](status.md#the-whole-server) with its domain.

## If the server is down

A server that is off, that cannot reach the network or whose disk is broken cannot send anything. No mail does not mean that all is well.

If you have to know about that as well, let something outside look at it: a monitoring service that opens one of your websites every minute, or a system of your own that runs [`simple-panel status`](status.md#an-account-that-may-only-look) over SSH.

## Looking, testing and changing

| Command | What it does |
|---|---|
| `sudo simple-panel notify show` | Says where the mails go, when the last one went out, and whether anything is wrong |
| `sudo simple-panel notify test` | Sends a test mail with the present settings |
| `sudo simple-panel notify setup` | Changes something. Leave an answer empty to keep what is there |
| `sudo simple-panel notify off` | Ends the mails and deletes the password |

The page **Server** shows the same under **Notifications**. Nobody can change it in the panel, so whoever has taken over an account of the panel cannot send the mails elsewhere or read the password.

If you enter another address, the first mail to it names everything that is there at that time.

## If no mail comes

Once nothing could be sent for a quarter of an hour, the dashboard warns of it and says what the mail server has answered. The server tries again by itself: after 5, 10, 20 and 40 minutes, and then every hour. Without any mail for a day it signs in at the mail server and leaves again, so you learn of a password that was changed before you need a mail.

| What it says | What helps |
|---|---|
| The mail server does not accept the user with this password | Many providers want an app password. Make one there, and run `sudo simple-panel notify setup` again |
| It does not take mails from an address | The sender has to be the address of the mailbox, or one that the provider knows as yours |
| It cannot be reached, or did not answer in time | Some hosting providers block the ports for mails. Try the other one of 465 and 587, or ask the hosting provider |
| It offers no encryption at this port | Use 465 or 587. Without encryption, the server sends nothing |
| It does not offer an encryption that can be trusted | The name of the mail server has to be the one in its certificate, usually the name that the provider lists in its help |

If the command says that the test mail was taken, but you do not find it, it is among the spam, or the provider of the recipient has refused it later. That then comes as a mail to the sender.

## What is in a mail

The names of your sites and what is wrong with them, so the mail provider can read that. There are no passwords in it, no commands of programs and cron jobs, and no links that let anybody in. Parts of a text can come from a site, such as an error of its program: an address of a website in there is written so that mail programs do not make a link of it.

The mails go out from a program of its own with a user of its own, `simple-panel-notify`. It has the password of the mail server and can reach the network, but sees neither the sites nor the database of the panel nor the backups. The password is in `/etc/simple-panel/notify.json`, which only root can read.

That file is not in the backups of the panel. After a [recovery](recovery.md#after-a-recovery) on another server, run `sudo simple-panel notify setup` there.

Mails that your websites send have nothing to do with this.
