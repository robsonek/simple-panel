# Overview

SimplePanel turns a clean Debian 13 into a server for websites, which you manage in the browser. It hosts PHP sites, static sites and reverse proxies, each of them isolated from the others.

These pages say how to do that. At the end of each page of the panel are **Documentation**, which is the same pages for the version that is installed, **Report a problem**, **Project page** and the version itself. Nearly every page also has a link **Help** at its top to the part that is about it.

## Where to begin

1. [Install the panel](installation.md) and create your account.
2. Do the [two steps that make the server safe](installation.md#two-steps-that-make-the-server-safe).
3. [Add a site](sites.md#adding-a-site). For [WordPress](wordpress.md) and [Laravel](laravel.md), there are pages with every step, and [Deployments](deployment.md) says how to bring a new version of a project to the server with one command. A [database](databases.md) is made on the tab of the site, in MariaDB or PostgreSQL. A site that needs a cache or a queue can have a [Redis](redis.md) of its own, and [programs that run all the time](programs.md), such as a worker of the queue.
4. Look at [Backups](backups.md), so that you know what you have when you need it.
5. Have the server [send you a mail](notifications.md) when something needs you.

## If something is wrong now

- **The server is gone, or a site is broken:** go to [Recovery](recovery.md).
- **You cannot sign in:** see [Lost access](access.md#lost-access).
- **A site shows an error:** see [If a site does not work](sites.md#if-a-site-does-not-work).
- **The disk is full:** see [The disk is full](backups.md#the-disk-is-full).

## What the panel does not do

It has no mail server, no DNS, no file manager, no phpMyAdmin and no accounts for customers. Everybody who can sign in to the panel is an administrator of the whole panel. The panel is in English, Brazilian and European Portuguese, Czech, Dutch, French, German, Italian, Polish, Spanish, Turkish and Ukrainian, and these pages are in English and Polish. The installer, the commands on the server and some messages of the server itself are only in English.

## Words that these pages use

- **On the server:** in an SSH session as the administrator, where you can use `sudo`. That is another login than the one of a site, see [Two kinds of logins](ssh.md#two-kinds-of-logins).
- **The directory of a site:** `/var/www/example.com`. Replace `example.com` with your domain everywhere, and words in capitals, such as `ADDRESS`, with what they stand for.
- **`nano`:** a simple editor for files on the server. Change the text, and then press Ctrl-O and Enter to save it, and Ctrl-X to leave.
- **If a command shows a long text and does not end,** press `q`.
