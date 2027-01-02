# Sites

A site is a domain with a directory of its own on the server. Each site has its own system user, and its own PHP if it needs one, so that none can read the files of another.

## Adding a site

1. Point the DNS of the domain to the server. You can also do that later, but until then browsers warn about the certificate of the site.
2. Open **Sites** and choose **Add site**.
3. Enter the domain. For one such as `example.com`, the panel offers to answer for `www.example.com` as well. More names go into **Other names (optional)**, which unfolds.
4. Choose what the site is, see below, and then **Create site**. The line below the kinds says which version of PHP the site gets and which directory visitors see. Unfold it to change that.
5. The tab **Overview** of the site says what to do next: add your SSH key, copy the files, and create a database if the site needs one.

A new site reaches the internet, its databases and the websites on this server, and nothing else here. If its application also uses something else on this server or in a private network, such as a mail server, [allow that](#an-application-that-needs-more) before you try it.

The user and the directory of a site are named after this domain, and stay so. The site itself can get [another name](#another-name-for-a-site) later.

### The kinds of sites

- **PHP application:** suits most PHP code.
- **WordPress:** settings that suit it. PHP files among the uploads never run. The panel does not install WordPress itself, see [WordPress](wordpress.md).
- **Laravel:** PHP that runs only through `index.php`, see [Laravel](laravel.md).
- **Static files:** HTML, images and other files. Nothing is executed.
- **Reverse proxy:** passes requests on to a program or another server.

### The public directory

Visitors see only what is in the public directory of the site, which is `public` unless you change it. Configuration, backups and everything else that is private belongs next to it and not into it.

The web server never hands out hidden files such as `.env`, or the source code of PHP. Files with the name `.htaccess` have no effect, because they are for another web server. What you need of them, you can write as redirects or as [directives of your own](own-settings.md#directives-for-nginx).

### A reverse proxy

Enter under **Forward requests to** where the requests go: scheme, host and port, for example `http://127.0.0.1:3000`. WebSockets work as well, and an upload can have up to 100 MB.

An application on this server has to run as a service of its own, which you set up as root. PHP, cron jobs, programs and SSH sessions of a site cannot choose a port to listen on: `npm start` or `npm run dev` ends there with `listen EPERM`. Let the application listen at `127.0.0.1`, at a port below 32768, because the system usually gives those above to any program that asks for one. Another site here only reaches it directly, past the password of its site, if you [allow that port](#what-a-site-reaches) for it.

The target cannot be an address at which a cloud hands out the secrets of the server, such as `169.254.169.254`: visitors of the site could read them there. It cannot be `168.63.129.16` either, where Azure tells its servers what to do. A name as the target is not checked for that, because its owner can change where it leads at any time, also to an address inside of this server or its network. So use only names that you trust.

If the target has `https`, its certificate has to be valid. Turn on **Accept any certificate** only for a target that you trust and that has no valid one.

## The overview of a site

The tab **Overview** says at a glance whether the site is well. **On the server** has a word for the site as a whole, and below it a row for each tab with what that tab says. A row leads to its tab, which has the details and the buttons.

On a phone, the tabs of a site are folded into one line with the name of the present one. Tap it to see the others.

If something is wrong or not certain, the word is about the worst of all that the site and its tabs have to say, and the sentences beside it name the tabs.

- **"In order":** the server matches the settings, and nothing on any tab needs you.
- **"In order, with a warning":** the same, but the server has something to tell about the site, which stands below.
- **"Disabled":** the site is turned off, as you wanted, and nothing else needs you.
- **"Something is wrong":** something does not work, for example a cron job that has failed or a program that does not run.
- **"Needs a look":** nothing is broken as far as is known, but a tab has something for you, such as a certificate that ends soon.
- **"Not certain":** the server could not say how something is.
- **"Not all was told in time":** the server was busy and has not answered everything within some seconds. That is no trouble of the site. Load the page again in a moment. If only the disk space was not told in time, its row alone says so.
- **"Not all is ready yet":** something is under way or still to come, such as the first backup of a new site.
- **"Not known":** the server has not answered about the site itself. What the panel knows without it still stands there.
- **"Needs attention" and "Not complete":** a change of the site was cut off or has not come to its end. The page says what to do.
- **"Missing":** the server does not have the site. The page says how to have it back.
- **"Restored" and "Not taken over":** the panel does not have the settings of the site yet, and says why.
- **"Changed":** somebody has changed files of the site on the server, or it has other settings there than in the panel. The page says which, and **Apply the settings again** puts it right.
- **"As before the job":** the last job failed or was interrupted. What that means for the site stands beside it.

For PHP sites, the panel also looks at the socket through which nginx sends requests to PHP. If the socket is missing or its permissions have changed, applying the settings again restarts PHP for that site and creates the socket again. If another file is in its place or the directory has unexpected permissions, the panel stops and asks you to check it on the server.

**Disk space** says how much the site takes, see [What takes space on the disk](server.md#what-takes-space-on-the-disk). Further down are the addresses, the public directory, and the directories and the user of the site. While a job of the site has not ended, the page waits for it before it asks the server.

In an SSH session of the site, `simple-panel status` shows how it is without the panel, see [Your own site](status.md#your-own-site).

If somebody changes files of the site's configuration by hand, the panel writes them again within six hours. Changes that are to stay belong into [files of your own](own-settings.md).

## Changing a site

The tab **Settings** changes the name of the site, its other names, what the site is, its PHP version and its public directory. That neither moves nor deletes files. **Change** beside the kind has the other kinds. After **Save and apply**, a page says what the change interrupts and what it opens, and asks for a code if it opens something. Another PHP version also restarts the [programs](programs.md) of the site, except those that have nothing to do with its code. The new configuration is tested first, and if the server refuses it, the site goes on as before.

### Another name for a site

1. Have the new name lead to this server in the DNS, as for a new site. The old one can go on doing that.
2. On the tab **Settings**, choose **Change** beside **Name**, enter the new name and choose **Continue**. If it does not lead here yet, nothing is changed, and the page shows the DNS record that is missing.
3. The next page says what stays and what changes. It asks for a code if the name is new to the site. After you have confirmed it, the site gets its certificate first and the name afterwards, without a break. If there is no certificate, everything stays as it was, and the job says why.

While **Send visitors of the old name to the new one** is ticked, whoever opens the old name gets to the same page under the new one, for as long as the old name leads to this server. The earlier names stand below the present one, and **Remove** ends that for one of them. If `www.` of the old name was a name of the site too, it goes the same way, and `www.` of the new name comes in its place if it leads here.

**On the server, the site keeps the name with which you have created it.** Its directory in `/var/www`, its user, databases, cron jobs, programs, Redis and backups stay as they are, so nothing in it stops working. Commands take the present name, for example `sudo simple-panel backup run --site NEW`.

**The application can know its address as well.** For [WordPress](wordpress.md#another-name-for-the-site), the page of the job shows the commands that change it. For [Laravel](laravel.md#another-name-for-the-site), it is a line in `.env`. Until then, links in its pages can lead to the old name.

If one of your [own redirects](#redirects) leads to the old name, change it when that name goes. If you have uploaded your own certificate, upload one first that is for the new name as well. Another site can have the old name once you have removed it here.

### Turning a site off

Take away the tick at **The site is enabled** and choose **Save and apply**. If you change nothing else, this happens at once, without a question and without a code, also if the server agent does not answer right now: then it happens as soon as the agent answers again. If you change other things as well, the next page asks about all of it. The site keeps its files, but every visitor gets an error (status 503), and its PHP and cron jobs stop. Its [programs](programs.md) have 30 seconds to finish what they are doing, and are ended then. Its databases stay, and so does its Redis with its data, if it has any.

Its SSH keys still let people in. If somebody has broken into the site, delete the keys on the tab **SSH** as well.

The server can refuse a site more of the [network](#what-a-site-reaches) than the panel says, for example because somebody has restored it on the server. Turning the site off does not open it then, and neither does a change of other settings while it is off. The same counts for the application behind a [reverse proxy](#a-reverse-proxy), if the panel has another one than the server. The tab **Network** shows the difference. **Apply the settings again** on the overview, and turning the site on, bring the network of the panel as well: they say what that opens, and need a code.

Turning the site on again needs a code. The page that asks for it says what the site is, which names it has, who can open it, and what it reaches in the network.

### Deleting a site

Unfold the last line of the tab **Settings**, enter the domain and choose **Continue**. The next page names everything that is lost, and for how long the last backup stays. It asks for a code. This deletes the site with its files, logs, databases, Redis, cron jobs, programs and SSH keys.

The panel makes a last backup first, and deletes nothing if that fails. As long as this backup is kept, which is 14 days unless you have changed that number, you can [bring the site back](backups.md#a-site-that-was-deleted) on the page **Backups**. This deletes a site on the server, without a last backup:

```sh
sudo simple-panel site delete example.com --without-backup
```

Only what is in an earlier backup can be brought back then. The panel goes on listing the site, until you delete it there as well.

## Who can open a site

The tab **Access** keeps visitors out or leads them elsewhere. Let's Encrypt can always check the site, whatever is set there.

**Who can open it** says how that is on the server right now. "Not certain" stands there if something speaks against it, for example because somebody has changed files of the site on the server, or because a job has not ended yet. If the server has other settings than the panel, those of the server count until you choose **Save and apply**.

### Redirects

Write one redirect in each line under **Single paths**: the old path, a space, and the new path or address.

```text
/old /new
/shop https://shop.example.com/
/sale /summer 302
```

Only the exact path is redirected, together with what comes after a `?`. Browsers remember a redirect. If it is not for good, add `302` at the end, as in the last line. A site can have 100 of them.

The box below sends the visitors of all other names to the domain of the site, for example from `www.example.com` to `example.com`. They get to the same page there.

### A password for the site

With a password, the browser asks for it before anything but the redirects is shown. That suits a site that is not finished yet. Unfold **Ask for a password** under **Password**, enter a user name, a password of at least 8 characters and a code, and choose the button **Ask for a password**. The panel cannot show it later. **Remove the password** opens the site to everybody again. If the panel says that something else opens together with the new password, read it, and enter the password and a new code once more.

These get past the password:

- The redirects, also those from other names to the domain of the site.
- What [directives of your own](own-settings.md) for nginx open, for example with `auth_basic off`.
- For a reverse proxy, whoever reaches the application behind it directly. That can be another site on this server for which you have allowed its port, see [What a site reaches](#what-a-site-reaches).

Without a trusted certificate for all names, the site also answers over http, and others can read the password on the way. The tab says so.

### Blocked addresses

Whoever comes from an address under **Blocked addresses** gets an error (status 403). You can enter up to 500 addresses and ranges, such as `198.51.100.0/24`.

### Cloudflare

If all names of the site are proxied at Cloudflare, turn on **Only answer visitors who come through Cloudflare**. Nobody can then get past the protection there by going to the server directly. The panel shows which names do not lead to Cloudflare yet, because nobody could open the site with those.

This does not keep out other customers of Cloudflare: they can send requests to your server through it, past the rules of your own zone. Against that, Cloudflare has Authenticated Origin Pulls with a certificate of your own, which the panel does not set up.

At Cloudflare, choose "Full (strict)" for SSL/TLS. With "Flexible", visitors only see an error about too many redirects. If a name has two parts before your domain, Cloudflare may have [no certificate](certificates.md#if-cloudflare-has-no-certificate) for it.

### HTTP/3

**Offer HTTP/3** makes a site faster over poor connections, as long as it has a certificate that browsers trust. The firewall of the server has the port 443 open for UDP, which this needs. If your provider has a firewall as well, open it there.

## What a site reaches

The network of every site is closed: its programs reach what nearly every site needs, and nothing else on this server or in its private networks. Then somebody who has broken into the site cannot go on from there to your other applications and servers. What a site needs besides, you allow on its tab **Network**, by its port or address.

Without that, a site reaches only this:

- the internet
- its databases of the panel, at `127.0.0.1`
- the websites on this server, also its own, over TCP and so not over HTTP/3
- name servers, also those in a private network
- what its own programs open for each other at a port that the system has chosen, as a browser for PDF files does
- for a reverse proxy, the application behind it, if **Forward requests to** has an address or `localhost` and no name

Everything else on this server is refused, such as a mail server, SSH, the panel, containers, a Redis that you have set up yourself and the applications behind other sites. So is everything in private networks: `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`, which Tailscale uses, and their like for IPv6. That holds for PHP, cron jobs, programs and SSH sessions of the site, and also while the site is disabled. A socket that is a file is no matter of the network, such as that of a program of your own below `/run`: who may open it, its permissions say.

**The application behind a reverse proxy is not restricted.** It is no part of the site: on this server it is a service of its own, which reaches what it reached before. For such a site, the closed network only counts for its SSH sessions and cron jobs. If somebody breaks into the application, this does not hold him up: restrict its service yourself if you need that.

If the server cannot [load the rules for that](server.md#the-rules-for-the-network), no site starts without them, and none can be created until that is repaired.

### An application that needs more

An application that you move here may use a service that you run on this server yourself. It is refused there at first, see [how that looks](#if-something-is-refused). So allow what it needs right after you have created the site, on its tab **Network**:

| What it uses | What to allow |
|---|---|
| A mail server on this server, as `localhost` or `127.0.0.1` | The port 25 of this server, or 587 if its settings have that. The application has to send over SMTP itself. `mail()` of PHP starts the program `sendmail`, and that of a mail server such as Postfix does not work in a site. See [Mails](php.md#mails), [WordPress](wordpress.md#mails) and [Laravel](laravel.md#mails) |
| A PostgreSQL that you have set up yourself | Its port, mostly 5432. A database from the tab [Databases](databases.md) needs nothing. A site that has one in PostgreSQL there cannot have an exception for 5432, see [A PostgreSQL or MariaDB of your own](databases.md#a-postgresql-or-mariadb-of-your-own-on-this-server) |
| A Redis that you have set up yourself | The port 6379. A [Redis of the panel](redis.md) needs nothing |
| A container on this server | The port that it publishes |
| A database of the panel, at another host than `127.0.0.1` | Nothing: enter `127.0.0.1` as the host in the settings of the application |
| A database or another server at `10.0.0.5`, for example, or in a VPN | That address with its port, as a private network |
| Another site on this server | Nothing, if it calls it by its domain |
| A mail provider, an API, or another server in the internet | Nothing |

The settings of the application have these addresses, often in `.env`, `wp-config.php` or `config.php`. The first thing that is missed is mostly a mail about a lost password, so try that one. The tab lists what was refused, see [If something is refused](#if-something-is-refused).

### If something is refused

The tab lists it for seven days, or until the server is restarted, under **Refused lately**. Each line says what the site has tried to reach, and when it was refused first. As long as everything of the site works, there is nothing to do.

If you know that the site needs it, unfold **Allow something else** at the top of the tab, enter the port or the address of the line into one of the two forms, and confirm it with a code. Think of who is there: at a port of this server it can be the application of another site, the panel, SSH or a container.

There is no button beside a line, because whoever has broken into the site can bring any line into the list. If many different things were refused, the tab says that something may be missing: then somebody may be looking around in the site.

Two things are refused and never listed: pings, and addresses at which clouds hand out the secrets of a server, such as `169.254.169.254`.

The log of the application says it as well, mostly in one of these ways, with an address and a port, for example `127.0.0.1:25` for the mail server on this server:

| Message | From |
|---|---|
| `Connection refused` | PHP, also about a database on another server, Redis, PostgreSQL, `ssh`, and `git` over SSH |
| `Failed to connect to ... port ...: Could not connect to server`, also as `cURL error 7` | WordPress, Laravel and other programs that use curl, and `git` over HTTPS |
| `Could not connect to SMTP host. Failed to connect to server` | WordPress, about mails |
| `ECONNREFUSED` | Node.js |
| `Can't connect to server on` | The command `mariadb` |
| `Operation not permitted` | Anything over UDP, and `ping` |

The message is the same if the service does not run, or listens at another port. The tab does not list that. So if something still does not work after you have allowed its port, look at the service.

The two forms:

- **A port of this server** is for `127.0.0.1`, `localhost` and every other address of this server. It counts for TCP and UDP, over IPv4 and IPv6. Whatever waits for connections at that port is reached then, whoever it belongs to. A container is reached at `127.0.0.1` and the port that it publishes, and not at the address of the container.
- **A server in a private network** is for another server or device. Enter its address, such as `10.0.0.5`, or a network, such as `10.0.0.0/24`: the narrower, the better. Enter its port if you know it, for example 5432 for PostgreSQL. With a port, that counts for TCP and UDP, and without one for everything there, also ping. The addresses at which clouds hand out the secrets of a server stay closed also within such a network. This server itself stays closed, also if one of its own addresses is in that network. Containers on this server that have an address there are opened, also at ports that they do not publish: `172.16.0.0/12` is what Docker uses mostly.

The application behind another site needs no exception if you call it by the domain of its site, such as `https://api.example.com`. The password of that site counts then.

A site can have 20 exceptions. The panel asks for a code before it allows something, because that also helps whoever has broken into the site. **Remove** takes an exception away again without a code. A port that the system gives to any program that asks for one, mostly those from 32768 on, cannot be allowed: let the application use a lower one.

The ports 53, 80, 443 and 3306 of this server cannot be allowed, because a site reaches what the panel has there without an exception. At 3306, that is MariaDB, once it is installed.

### What the tab says

- **Closed:** the rules are in place, and the site reaches only what is said there.
- **Open for now:** the rules are missing, so the site reaches everything. The panel brings them back by itself, mostly within seconds. If that stays, look at the [dashboard](server.md#the-dashboard).
- **Not certain:** something is wrong with the rules. The [dashboard](server.md#the-dashboard) says what to do.
- **Not known:** the panel could not find it out. Load the page again in a moment.

If the server has other settings than the panel for the network, for the application behind a reverse proxy or for whether the site is enabled, for example because a change waits for its turn or has failed, the tab says so at the top and shows both. What the server has counts. An exception that only one of them has says so, and the forms have what the panel has. Whatever you change on this tab brings all settings of the site to the server, so the question before it also names what else that changes. If the settings of the panel would open something that the server refuses now, the panel asks for a code before it applies them, also if you change something else, such as the limits of PHP. It does the same if it cannot find out at that moment what the server has.

## If a site does not work

- **404 Not Found, or 403 Forbidden.** The public directory is empty, or the files are in another one. The tab **Overview** says which one it is.
- **500, or an empty page.** The tab **Logs** has the errors of PHP, see [Logs](logs.md).
- **502 Bad Gateway.** PHP, or the program behind a reverse proxy, does not answer. The page **Server** shows whether the PHP of the site runs.
- **503.** The site is disabled, or it gets too many requests at the same moment.
- **Its log has "Connection refused" or "Could not connect to server".** The site is not allowed to reach the service, see [If something is refused](#if-something-is-refused), or the service does not run.
- **The browser warns about the certificate.** See [If no certificate comes](certificates.md#if-no-certificate-comes).
- **An upload is too large.** The limit is on the tab **PHP**.
- **It has become slow after many deployments.** Each one has to end with `simple-panel site reload`, see [Deployments](deployment.md#why-the-reload-comes-last).
- **It has worked before.** Go back to a backup, see [One site is broken](recovery.md#one-site-is-broken).
