# Security

The panel is made to be reached from the internet, without a VPN. This page says what protects the server, what does not, and what is up to you.

## What is up to you

1. Run [`sudo simple-panel ssh confirm`](installation.md#two-steps-that-make-the-server-safe), so that SSH accepts only keys.
2. Have [backups outside of the server](backups.md#a-remote-place-on-s3), at best in a place [where nothing can be deleted](backups.md#if-somebody-takes-the-server-over).
3. Keep the recovery key somewhere else than on the server.
4. Update what is in the sites: WordPress, its plugins, and the packages of your projects. The panel does not do that.
5. Look at the **Dashboard** from time to time.
6. If you always come from the same addresses, [let only those in](access.md#letting-only-some-addresses-in).

## What protects the server

- **Two locks, and a third one if you want:** your password, then a code from an authenticator app. nginx can ask for [another password before that](access.md#a-password-in-front-of-the-panel). Whatever gives lasting access or destroys something asks for a new code each time.
- **Passkeys:** a [passkey](access.md#passkeys) can take the place of your password and the code, but not of the password that nginx can ask for. What it confirms is exactly what the page shows, once: the signature is worth nothing for another site, another form or another session. It is made for the domain of the panel and has to check who you are each time. The panel stores nothing with which somebody could sign in.
- **Two processes:** the one that answers the browser has no rights on the server. It can only ask a second one, which runs as root, for an operation from a fixed list. There is no operation such as "run this command" or "write this file".
- **Mails without rights:** if you have [notifications](notifications.md), a program with a user of its own sends them. It has the password of the mail server, and sees neither the sites nor the backups nor the database of the panel. The panel in turn does not have that password.
- **A panel that no site reaches:** it has the port of the websites, but refuses whatever comes from the server itself before it makes a page, also through a [reverse proxy](sites.md#a-reverse-proxy). No site can get its name. If the [public address of the server is at your provider](#what-remains), a site reaches the sign-in there like everybody else.
- **Isolated sites:** each site has its own user, its own PHP process and its own sandbox for PHP, cron jobs, programs and SSH. The only thing that a site can have root do is to reload its own PHP and restart its own programs, and it can say nothing about how. It can also ask how it is itself, which changes nothing and tells nothing about the server or other sites.
- **Careful changes:** configuration is tested before it is used, and the previous one comes back if something fails.
- **Updates:** they are installed every day, and do not wait for a new version of the panel.
- **Packages that you can check:** those of the panel are signed with a key that is not at GitHub, and [everybody can check](installation.md#where-a-package-comes-from) that they were built from the public code.
- **No reports without your consent:** PHP would report its version to the author of its packages at every start, and the panel keeps that on the server until you allow it, see [What PHP reports](access.md#what-php-reports).
- **Blocked addresses:** whoever enters five wrong passwords for SSH within ten minutes is kept out of it for an hour. At the panel, he waits 15 minutes, and everybody else behind his address keeps the websites.
- **A sign-in that anybody may see:** without an account, somebody can only ask for the sign-in, a link for a new account, which nobody can guess, and the files of these pages. All of that has limits for each address, and what is sent there is small and ends after ten seconds. Whoever is signed in goes on while others guess. If very many networks attack at once, the panel takes at most 512 MB of memory, and starts again by itself if that is not enough. On a server that has not clearly more than that left, the system can still end programs of websites.
- **Guesses of others do not count for a browser that you have used:** one with which you have signed in is known for 90 days, until your next new password, and has five attempts of its own every 15 minutes. It proves that with a cookie that opens nothing: whoever steals it can try as many passwords, and still needs yours and a code. A passkey has no such limit, because nobody can guess one. Strangers who guess can keep a new device waiting, and [this helps against it](access.md#lost-access).

## What a site cannot do

A program that builds a sandbox of its own does not work as a site, for example Chrome without `--no-sandbox` or containers without root, and neither do programs of 32 bits. A site cannot choose a port to listen on.

In the network, a site can use TCP, UDP and ping, which is all that websites and their tools need. Other protocols, such as SCTP, are refused, because hardly anybody uses them and mistakes in them could go unnoticed for years. A program that prefers MPTCP where it can have it, as many in Go do, goes on with TCP by itself. This holds for the users of sites, whose numbers are from 20000 to 29999, and not for other programs on the server.

Programs of a site can talk to each other over a socket that is a file in its directory. A site cannot connect to a socket with an abstract name, which is written as `@name` and is no file, not even to its own. It can still listen at one, and other users of the server reach it there, so let a program listen at a file.

This counts before the first program of a site starts.

### Its programs

A [program that runs all the time](programs.md) can do what a cron job of the site can do, and no more: it runs as the same user in the same sandbox. Whoever has taken over the site cannot add one, because that needs the panel and a code. But he can change the files that a program runs, and then his code runs all the time. He can also pause the programs of this site with `simple-panel program`, which the panel shows, and none of another site. Disabling the site ends it within 30 seconds.

### Its Redis

Only the site itself reaches its [Redis](redis.md), and whoever runs programs in the site: it has no password and listens on no port, and no other site can open its socket or its files. Somebody who has taken over the site can read, change and delete everything in it, including the sessions of visitors. He can also keep it busy, and lift the limit of its memory: then only the limit for the whole site holds, which is 75 % of the memory of the server for its PHP, cron jobs, programs, Redis and PostgreSQL together. It runs as the user of the site in a sandbox that is stricter than that of PHP and has no network, so he gets no further with it than with the site.

### Its databases

In **PostgreSQL**, each site with a database has a server of its own. It runs as the user of the site in a sandbox that is stricter than that of PHP: it sees no files but its own data, and starts no other programs. No other site reaches it. Somebody who has taken over the site can do everything in it, also as its administrator `postgres`, and stop it. But he gets no further with it than with the site, and if he uses up its connections, its locks or its memory, only this site has to wait.

**MariaDB** is there once for all sites. The user of a database reaches only that one, and never those of other sites. But a site that was taken over can keep MariaDB busy, and then the others wait for their databases as well.

## What remains

A site connects to services on the server and in its private networks only if you [allow it](sites.md#what-a-site-reaches). The application behind a reverse proxy is not restricted by that. Require authentication even when a service listens only on localhost. Give each site its own credentials and grant them access only to that site's data.

Without any exception, a site still reaches this:

- **Name servers:** port 53 of this server and of the addresses in private networks, over UDP and TCP. If you run a name server there that takes changes or hands out whole zones without a key, give it one.
- **The whole internet.** If the public address of this server is not on the server itself but at your provider, as at AWS, Google Cloud and Oracle Cloud, it is a part of the internet: the site then reaches there what everybody reaches, such as SSH and the panel, as far as the firewalls let it.
- **The name server of Azure at 168.63.129.16.** At every other port of this address, where Azure tells its servers what to do, the site is refused. The addresses at which clouds hand out the secrets of a server are closed at all ports, also if you allow a network around them.
- **A private network behind a NAT64 prefix of your provider.** The panel knows only the usual prefixes, `64:ff9b::/96` and `64:ff9b:1::/48`.
- **What MariaDB reaches,** if you have turned on an engine such as FEDERATED, see [Other databases](databases.md#other-databases).

A database with [direct access](databases.md#direct-access) is only protected by the firewall and its password. All such databases in MariaDB share their addresses: whoever is let in for one of them reaches the sign-in of each other one. In PostgreSQL, each has its own, but whoever breaks into the site can let in others from these addresses without a password. Turn the access off once nobody needs it any more.

The kernel keeps one list of the connections of all programs together. A site can fill it, and then new connections fail for everybody until there is room again. `sudo journalctl -k` has "nf_conntrack: table full, dropping packet" then.

A site can find out which other sites are on the server, and often what they run: the list of users and the list of all open sockets are for every program of a server, and the names of sites are in both. The way in which a connection fails tells it the same about a port: whether somebody listens there. It cannot read their files, databases or requests.

Do not give a site a name below the domain of the panel, such as `shop.panel.example.com`. Browsers let such a site ask for passkeys of the panel. It cannot sign in with what it gets, because the browser signs the address of the page as well. But if you agree to its question, it could replace your passkey with one that the panel does not know. Then you sign in with your password and a code, and add a new one.

The sites share disk space. The panel sets no quota for the space or the number of files a site can use. It warns once a disk is [almost full](server.md#a-disk-that-is-almost-full), also if that is the number of files, and shows what each site takes. A site that was taken over can fill a disk within minutes nevertheless.

Somebody who takes over the web process of the panel cannot become root, but can change and delete sites. He can also bring back a site that was deleted, as long as there is a backup of it, and then read its files and databases. If nobody may get at those any more, [remove its backups](backups.md#removing-backups-by-hand) on the server and in the remote place. He cannot delete a backup, but the backups of a site that was deleted expire after two weeks, unless you have chosen another time. Only a remote place that refuses deletions helps against somebody who is root, see [If somebody takes the server over](backups.md#if-somebody-takes-the-server-over).

The project is young. Many reviews and tests on real Debian machines have gone into it, but no independent security audit yet.

## If somebody has broken into a site

1. [Turn the site off](sites.md#turning-a-site-off), and delete its SSH keys. That stops its PHP, its cron jobs and its programs, and ends its SSH sessions. If one of its databases has [direct access](databases.md#direct-access), turn that off as well.
2. Look at the tabs **Cron** and **Programs**, and delete what you do not know.
3. Restore the files and databases from a backup of before the break-in, see [One site is broken](recovery.md#one-site-is-broken).
4. Give each database a [new password](databases.md#a-lost-password), and change all other passwords that were in the files of the site.
5. Update the application and its plugins before you turn the site on again. Otherwise it happens again.

If the site has Redis or a database in PostgreSQL, restore the databases as well and not only the files. Only that empties Redis, so that the sessions of the time before the break-in end, and only that gives the site a new PostgreSQL, in which nothing is left of what somebody has added, such as a user of his own.

Other sites cannot be read from there. But if one of them has the same hole or the same passwords, look at it as well.

## Reporting a security problem

Use [a private report](https://github.com/robsonek/simple-panel/security/advisories/new) and not a public issue. For everything else, [open an issue](https://github.com/robsonek/simple-panel/issues).
