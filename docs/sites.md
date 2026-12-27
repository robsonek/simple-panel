# Sites

A site is a domain with a directory of its own on the server. Each site has its own system user, and its own PHP if it needs one, so that none can read the files of another.

## Adding a site

1. Point the DNS of the domain to the server. You can also do that later, but until then browsers warn about the certificate of the site.
2. Open **Sites** and choose **Add site**.
3. Enter the domain. For one such as `example.com`, the panel offers to answer for `www.example.com` as well. More names go into **Other names (optional)**.
4. Choose what the site is, see below, and then **Create site**.
5. The tab **Overview** of the site says what to do next: add your SSH key, copy the files, and create a database if the site needs one.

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

An application on this server has to run as a service of its own, which you set up as root. PHP, cron jobs, programs and SSH sessions of a site cannot choose a port to listen on. Let the application listen at `127.0.0.1`, at a port below 32768. Every site here can connect to it directly, past the password of its site.

If the target has `https`, its certificate has to be valid. Turn on **Accept any certificate** only for a target that you trust and that has no valid one.

## The overview of a site

The tab **Overview** shows the addresses, the certificate and the directories of the site. It also compares the site with what is really on the server. If something is different, it says what, and **Apply the settings again** puts it right.

For PHP sites this includes the socket through which nginx sends requests to PHP. If the socket is missing or its permissions have changed, applying the settings again restarts PHP for that site and creates the socket again. If another file is in its place or the directory has unexpected permissions, the panel stops and asks you to check it on the server.

Under **Disk space** it says how much the site takes, see [What takes space on the disk](server.md#what-takes-space-on-the-disk).

In an SSH session of the site, `simple-panel status` shows how it is without the panel, see [Your own site](status.md#your-own-site).

If somebody has changed files of the site's configuration by hand, the panel shows that and leaves them alone. But whatever you save for the site writes them again, and then these changes are lost. Changes that are to stay belong into [directives of your own](own-settings.md#directives-for-nginx).

## Changing a site

The tab **Settings** changes the other names, what the site is, its PHP version and its public directory. That neither moves nor deletes files. The new configuration is tested first, and if the server refuses it, the site goes on as before.

### Turning a site off

Take away the tick at **The site is enabled** and choose **Save and apply**. The site keeps its files, but every visitor gets an error (status 503), and its PHP and cron jobs stop. Its [programs](programs.md) have 30 seconds to finish what they are doing, and are ended then. Its Redis keeps running with its data, if it has any.

Its SSH keys still let people in. If somebody has broken into the site, delete the keys on the tab **SSH** as well.

### Deleting a site

Enter the domain and a code at the end of the tab **Settings**, and choose **Delete site**. This deletes the site with its files, logs, databases, Redis, cron jobs, programs and SSH keys.

The panel makes a last backup first, and deletes nothing if that fails. As long as this backup is kept, which is 14 days unless you have changed it, you can [bring the site back](backups.md#a-site-that-was-deleted) on the page **Backups**. This deletes a site on the server, without a last backup:

```sh
sudo simple-panel site delete example.com --without-backup
```

Only what is in an earlier backup can be brought back then. The panel goes on listing the site, until you delete it there as well.

## Who can open a site

The tab **Access** keeps visitors out or leads them elsewhere. Let's Encrypt can always check the site, whatever is set there.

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

With a password, the browser asks for it before anything but the redirects is shown. That suits a site that is not finished yet. Enter a user name and a password of at least 8 characters under **Password**, and choose **Ask for a password**. The panel cannot show it later. **Remove the password** opens the site to everybody again.

### Blocked addresses

Whoever comes from an address under **Blocked addresses** gets an error (status 403). You can enter up to 500 addresses and ranges, such as `198.51.100.0/24`.

### Cloudflare

If all names of the site are proxied at Cloudflare, turn on **Only answer visitors who come through Cloudflare**. Nobody can then get past the protection there by going to the server directly. The panel shows which names do not lead to Cloudflare yet, because nobody could open the site with those.

At Cloudflare, choose "Full (strict)" for SSL/TLS. With "Flexible", visitors only see an error about too many redirects.

### HTTP/3

**Offer HTTP/3** makes a site faster over poor connections, as long as it has a certificate that browsers trust. The firewall of the server has the port 443 open for UDP, which this needs. If your provider has a firewall as well, open it there.

## If a site does not work

- **404 Not Found, or 403 Forbidden.** The public directory is empty, or the files are in another one. The tab **Overview** says which one it is.
- **500, or an empty page.** The tab **Logs** has the errors of PHP, see [Logs](logs.md).
- **502 Bad Gateway.** PHP, or the program behind a reverse proxy, does not answer. The page **Server** shows whether the PHP of the site runs.
- **503.** The site is disabled, or it gets too many requests at the same moment.
- **The browser warns about the certificate.** See [If no certificate comes](certificates.md#if-no-certificate-comes).
- **An upload is too large.** The limit is on the tab **PHP**.
- **It has become slow after many deployments.** Each one has to end with `simple-panel site reload`, see [Deployments](deployment.md#why-the-reload-comes-last).
- **It has worked before.** Go back to a backup, see [One site is broken](recovery.md#one-site-is-broken).
