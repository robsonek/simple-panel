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

The port is 587 unless you give another one with `--smtp-port`. The mails are from the user of the mail server; if that is no address, or if they are to come from another one, add `--from`. If you change the settings later, the sender stays as it is until you enter another user or another sender.

## What you get

A mail names what is new, mostly in the same words as the dashboard, with the command that helps if there is one. The program that sends the mails knows these commands itself and takes none from anybody else; if it does not know one, the mail says that the dashboard has it. Below that is what is over, and what is still there from an earlier mail.

- **Urgent problems come after five to ten minutes,** such as MariaDB that does not run. These are red on the dashboard. Something that lasts only a moment, as when an update restarts a service, makes no mail.
- **Warnings come after half an hour.** On the dashboard, these are below **Can wait**, such as an update for which the server has to be restarted.
- **What is over comes after a quarter of an hour** without the problem. If something else about the same is wrong by then, such as a service that did not run and is turned off now, both are told as over together.
- **A problem that stays comes once,** and once more if it gets worse. There are no reminders.
- **What comes back is told again.** At the third time within a day, the mail says that it comes and goes. From then on, you only get one more when it has stayed away for six hours.
- **What comes at the same time is in one mail,** and there are at most 20 mails within a day. Two kinds do not count for that: urgent ones, and the first one of the day about each site. The rest waits, and comes later if it is still there. If more than 200 things are new or over at once, a mail says how many are left, and the next ones have those.
- **One website cannot use up your mails.** At most four a day go out because of one site, and six if some of them are urgent. After that nothing about this site makes a mail until the first ones are a day old; the last mail says so, and the dashboard has the rest. What is urgent for the server or for another site always comes in its usual time, whatever a site does that somebody has broken into. If more than thirty mails about urgent things of the server go out within a day, the next ones are collected for half an hour each. Only if more than fifteen sites are taken over at once, what is urgent for the others can have to wait; for the server it still comes.

What could not be looked at counts neither as a problem nor as solved. So while a site is being changed or is turned off, no mail says that its broken program works again: that only comes once it was looked at. What is only under way makes no mail either: a backup that takes half the night, an update that stops a service for some minutes, a restore, or a certificate that is being ordered. If something cannot be found out for six hours, that is a mail of its own.

A backup of a single site that has failed is in the mails as well. If the site has no recent backup in any place, that is urgent, see [When a backup fails](backups.md#when-a-backup-fails).

Some things are only on the dashboard and in no mail, such as a change of the firewall that failed or was interrupted, see [The whole server](status.md#the-whole-server). A cron job that has failed is not on the dashboard, and so not in a mail either. The pages of the site show that, and so does [`simple-panel status`](status.md#the-whole-server) with its domain.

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

The page **Server** shows the same under **More**, in the line **Notifications**. Nobody can change it in the panel, so whoever has taken over an account of the panel cannot send the mails elsewhere or read the password.

If you enter another address, the first mail to it names everything that is there at that time.

## If no mail comes

Once nothing could be sent for a quarter of an hour, the dashboard warns of it and says what the mail server has answered. The server tries again by itself: at first after five minutes, then less and less often, and in the end every hour. Without any mail for a day it signs in at the mail server and leaves again, so you learn of a password that was changed before you need a mail.

| What it says | What helps |
|---|---|
| The mail server does not accept the user with this password | Many providers want an app password. Make one there, and run `sudo simple-panel notify setup` again |
| It does not take mails from an address | The sender has to be the address of the mailbox, or one that the provider knows as yours |
| It cannot be reached, or did not answer in time | Some hosting providers block the ports for mails. Try the other one of 465 and 587, or ask the hosting provider |
| It offers no encryption at this port | Use 465 or 587. Without encryption, the server sends nothing |
| It answers with more than any mail server has to say, or the program that sends the mails has ended in the middle of an attempt | Something else than a mail server is at this address, or stands in between. Check the name and the port |
| It does not offer an encryption that can be trusted | The name of the mail server has to be the one in its certificate, usually the name that the provider lists in its help |

If the command says that the test mail was taken, but you do not find it, it is among the spam, or the provider of the recipient has refused it later. That then comes as a mail to the sender.

## What is in a mail

The names of your sites and what is wrong with them, so the mail provider can read that. There are no passwords in it, no commands of programs and cron jobs, and no links that let anybody in. Parts of a text can come from a site, such as an error of its program: an address in there that begins with `http://` or `https://` is written so that mail programs do not make a link of it. Many make one of a bare name such as `example.com` all the same.

The mails go out from a program of its own with a user of its own, `simple-panel-notify`. It has the password of the mail server and can reach the network, but sees neither the sites nor the database of the panel nor the backups. The password is in `/etc/simple-panel/notify.json`, which only root can read.

That file is not in the backups of the panel. After a [recovery](recovery.md#after-a-recovery) on another server, run `sudo simple-panel notify setup` there.

Mails that your websites send have nothing to do with this.
