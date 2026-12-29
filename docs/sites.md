# Sites

A site is a domain with a directory of its own on the server. Each site has its own system user, and its own PHP if it needs one, so that none can read the files of another.

## Adding a site

1. Point the DNS of the domain to the server. You can also do that later, but until then browsers warn about the certificate of the site.
2. Open **Sites** and choose **Add site**.
3. Enter the domain. For one such as `example.com`, the panel offers to answer for `www.example.com` as well. More names go into **Other names (optional)**, which unfolds.
4. Choose what the site is, see below, and then **Create site**. The line below the kinds says which version of PHP the site gets and which directory visitors see. Unfold it to change that.
5. The tab **Overview** of the site says what to do next: add your SSH key, copy the files, and create a database if the site needs one.

A new site reaches the internet, its databases and the websites on this server, and nothing else here. If its application also uses something else on this server or in a private network, such as a mail server or PostgreSQL, [allow that](#an-application-that-needs-more) before you try it.

The domain of a site is fixed, because its user and directory are named after it. For another one, add a new site and copy the files and the database there.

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

An application on this server has to run as a service of its own, which you set up as root. PHP, cron jobs, programs and SSH sessions of a site cannot choose a port to listen on: `npm start` or `npm run dev` ends there with `listen EPERM`. Let the application listen at `127.0.0.1`, at a port below 32768, because the system usually gives those above to any program that asks for one. A site here whose [network is open](#what-a-site-reaches) can connect to it directly, past the password of its site.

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

If somebody has changed files of the site's configuration by hand, the panel shows that and leaves them alone. But whatever you save for the site writes them again, and then these changes are lost. Changes that are to stay belong into [directives of your own](own-settings.md#directives-for-nginx).

## Changing a site

The tab **Settings** changes the other names, what the site is, its PHP version and its public directory. That neither moves nor deletes files. **Change** beside the kind has the other kinds. After **Save and apply**, a page says what the change interrupts and what it opens, and asks for a code if it opens something. Another PHP version also restarts the [programs](programs.md) of the site, except those that have nothing to do with its code. The new configuration is tested first, and if the server refuses it, the site goes on as before.

### Turning a site off

Take away the tick at **The site is enabled** and choose **Save and apply**. If you change nothing else, this happens at once, without a question and without a code, also if the server agent does not answer right now: then it happens as soon as the agent answers again. If you change other things as well, the next page asks about all of it. The site keeps its files, but every visitor gets an error (status 503), and its PHP and cron jobs stop. Its [programs](programs.md) have 30 seconds to finish what they are doing, and are ended then. Its Redis keeps running with its data, if it has any.

Its SSH keys still let people in. If somebody has broken into the site, delete the keys on the tab **SSH** as well.

The server can keep the [network](#what-a-site-reaches) of a site more closed than the panel says, for example because somebody has closed it on the server. Turning the site off does not open it then, and neither does a change of other settings while it is off. The same counts for the application behind a [reverse proxy](#a-reverse-proxy), if the panel has another one than the server. The tab **Network** shows the difference. **Apply the settings again** on the overview, and turning the site on, bring the network of the panel as well: they say what that opens, and need a code.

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
- For a reverse proxy, whoever reaches the application behind it directly. That can be another site on this server whose network is open, see [What a site reaches](#what-a-site-reaches).

Without a trusted certificate for all names, the site also answers over http, and others can read the password on the way. The tab says so.

### Blocked addresses

Whoever comes from an address under **Blocked addresses** gets an error (status 403). You can enter up to 500 addresses and ranges, such as `198.51.100.0/24`.

### Cloudflare

If all names of the site are proxied at Cloudflare, turn on **Only answer visitors who come through Cloudflare**. Nobody can then get past the protection there by going to the server directly. The panel shows which names do not lead to Cloudflare yet, because nobody could open the site with those.

This does not keep out other customers of Cloudflare: they can send requests to your server through it, past the rules of your own zone. Against that, Cloudflare has Authenticated Origin Pulls with a certificate of your own, which the panel does not set up.

At Cloudflare, choose "Full (strict)" for SSL/TLS. With "Flexible", visitors only see an error about too many redirects.

### HTTP/3

**Offer HTTP/3** makes a site faster over poor connections, as long as it has a certificate that browsers trust. The firewall of the server has the port 443 open for UDP, which this needs. If your provider has a firewall as well, open it there.

## What a site reaches

The programs of a site can connect to other servers and to services on this one. The network of a new site is closed: it reaches what nearly every site needs, and nothing else on this server or in its private networks. Then somebody who has broken into the site cannot go on from there to your other applications and servers. The tab **Network** shows what a site reaches and changes it.

A site from before version 0.5 is open, and stays so until you [close it](#closing-the-network): it reaches everything on this server and in its private networks, also the application behind another site, past the password there. That is no fault, and no site is closed by an update. The page **Server** [recommends](server.md#sites-that-reach-everything) to close those that are open.

A closed site reaches only this:

- the internet
- its databases, at `127.0.0.1`
- the websites on this server, also its own, over TCP: a program that insists on HTTP/3, which uses UDP, needs an exception for port 443
- name servers, also those in a private network
- what its own programs open for each other at a port that the system has chosen, as a browser for PDF files does
- for a reverse proxy, the application behind it, if **Forward requests to** has an address or `localhost` and no name

Everything else on this server is refused, such as a mail server, SSH, the panel, containers, a Redis that you have set up yourself and the applications behind other sites. So is everything in private networks: `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`, which Tailscale uses, and their like for IPv6. That holds for PHP, cron jobs, programs and SSH sessions of the site, and also while the site is disabled. A socket that is a file is no matter of the network, such as that of PostgreSQL below `/run/postgresql`: who may open it, its permissions say.

**The application behind a reverse proxy is not restricted.** It is no part of the site, and nothing here closes its network: on this server it is a service of its own, which reaches what it reached before. For such a site, the closed network only counts for its SSH sessions and cron jobs. If somebody breaks into the application, this does not hold him up: restrict its service yourself if you need that.

On a server that [knows no such rules](server.md#the-rules-for-the-network), no site can be closed. A new one is open there, the page says so before you begin, and it takes a code.

### An application that needs more

An application that you move here may use a service that you run on this server yourself. In a new site it is refused there at first, see [how that looks](#if-something-is-refused). So allow what it needs right after you have created the site, on its tab **Network**:

| What it uses | What to allow |
|---|---|
| A mail server on this server, as `localhost` or `127.0.0.1` | The port 25 of this server, or 587 if its settings have that. The application has to send over SMTP itself. `mail()` of PHP starts the program `sendmail`, and that of a mail server such as Postfix does not work in a site. See [Mails](php.md#mails), [WordPress](wordpress.md#mails) and [Laravel](laravel.md#mails) |
| PostgreSQL on this server | The port 5432 |
| A Redis that you have set up yourself | The port 6379. A [Redis of the panel](redis.md) needs nothing |
| A container on this server | The port that it publishes |
| A database or another server at `10.0.0.5`, for example, or in a VPN | That address with its port, as a private network |
| Another site on this server | Nothing, if it calls it by its domain |
| A mail provider, an API, or another server in the internet | Nothing |

The settings of the application have these addresses, often in `.env`, `wp-config.php` or `config.php`. The first thing that is missed is mostly a mail about a lost password, so try that one. The tab lists what was refused, see [If something is refused](#if-something-is-refused).

### Closing the network

The tab **Network** of a site that is open has the section **Close the network**. It lists what stops then: what the site has connected to within the last 30 days, or since the server was started, and what a closed network refuses. Choose the button and read the question, which also says since when the panel has notes. The site then reaches only what every closed one does. Connections that the site has at that moment to what it does not reach any more end. Visitors notice nothing, unless the site needs one of these itself.

If the site needs something from the list, allow it on the same tab as soon as the network is closed, see [If something is refused](#if-something-is-refused). The list stays there: unfold **Used while the network was open**. Only the mail server of Debian on this server can have the box **Keep**, if the panel is certain that nobody else can be at its port. If you tick that, mails go on without a break. If somebody else can be there by the time you close the network, the tab says so and keeps your tick.

Everything that runs in the site gets into this list, also what somebody does who has broken into it. So an entry does not mean that the site needs it. A job that runs once a month may be missing, above all soon after a restart of the server. If the list was full at some time, or is too long to be shown, the tab says so: then somebody may be looking around in the site.

If you are not sure what a site uses, close its network when you can try everything afterwards: have it send a mail, such as one for a lost password, and open the pages that need another service.

### If something is refused

The tab lists it for seven days, or until the server is restarted, under **Refused lately**. Each line says what the site has tried to reach, who is there today as far as the panel knows, and when it was refused first. As long as everything of the site works, there is nothing to do. Otherwise:

1. Read who is there. It can be the application of another site, the panel, SSH or a container, and the panel cannot always tell. That nobody listens at a port says little: something can be there tomorrow.
2. If you know that the site needs it, unfold **Allow something else** at the top of the tab, enter the port or the address of the line into one of the two forms, and confirm it with a code.

There is no button for that, because whoever has broken into the site can bring any line into the list. Only the mail server of Debian on this server can have **Allow** beside it, if the panel is certain that nobody else can be at its port. A server that has containers, or rules that forward connections, has no such button at all: something else than what listens at a port can be behind it there, and the tab says so.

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

**Let this site reach everything** opens the network again and forgets the exceptions.

### What the tab says

- **Closed:** the settings on the server close the network, and the rules for that are in place.
- **Open:** the site reaches everything.
- **Open for now:** the network should be closed, but the rules for that are missing. The panel brings them back by itself, mostly within seconds. If that stays, look at the [dashboard](server.md#the-dashboard).
- **Not certain:** the network should be closed, or was to be opened, but something is wrong with the rules. The [dashboard](server.md#the-dashboard) says what to do.
- **Not known:** the panel could not find it out. Load the page again in a moment.

If the server has other settings than the panel for the network, for the application behind a reverse proxy or for whether the site is enabled, for example because a change waits for its turn or has failed, the tab says so at the top and shows both. What the server has counts. An exception that only one of them has says so, and the forms have what the panel has. Whatever you change on this tab brings all settings of the site to the server, so the question before it also names what else that changes. If the settings of the panel would open something that the server refuses now, the panel asks for a code before it applies them, also if you change something else, such as the limits of PHP. It does the same if it cannot find out at that moment what the server has.

## If a site does not work

- **404 Not Found, or 403 Forbidden.** The public directory is empty, or the files are in another one. The tab **Overview** says which one it is.
- **500, or an empty page.** The tab **Logs** has the errors of PHP, see [Logs](logs.md).
- **502 Bad Gateway.** PHP, or the program behind a reverse proxy, does not answer. The page **Server** shows whether the PHP of the site runs.
- **503.** The site is disabled, or it gets too many requests at the same moment.
- **Its log has "Connection refused" or "Could not connect to server".** If its network is closed, see [If something is refused](#if-something-is-refused). Otherwise the service that it needs does not run.
- **The browser warns about the certificate.** See [If no certificate comes](certificates.md#if-no-certificate-comes).
- **An upload is too large.** The limit is on the tab **PHP**.
- **It has become slow after many deployments.** Each one has to end with `simple-panel site reload`, see [Deployments](deployment.md#why-the-reload-comes-last).
- **It has worked before.** Go back to a backup, see [One site is broken](recovery.md#one-site-is-broken).
