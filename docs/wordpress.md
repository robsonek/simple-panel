# WordPress

The panel prepares a site for WordPress, but does not install it. These are the steps from an empty site to one that works. Replace `example.com` with your domain.

Point the DNS of the domain to the server first. The site then gets its certificate from Let's Encrypt by itself. Until then, browsers warn about the one that the server has made.

If the site has another public directory than `public`, use that one in the commands.

## From an empty site to WordPress

1. **The site.** Open **Sites**, choose **Add site**, enter the domain and choose **WordPress**.

2. **Your key.** On the tab **SSH** of the site, add your public SSH key. The page then shows the command with which you log in.

3. **The database.** On the tab **Databases**, create one of the kind **MariaDB**. Note its name, its user and the password, which is only shown once.

4. **The files.** Log in with the command from the tab **SSH**. You are in the directory of the site. This downloads WordPress into its public directory:

   ```sh
   curl -sS https://wordpress.org/latest.tar.gz | tar xz --strip-components=1 -C public
   ```

   You can also copy the files into `public` over SFTP, for example those of a site that you move here.

   **Do step 5 right after this.** Until then, anybody who opens the site can install it for himself and run his own programs in it, and there are robots that look for new domains to do just that. If you cannot go on at once, set a password on the tab **Access** before you copy the files. The same is true for the files of another site without its `wp-config.php`.

5. **The installation.** Open `https://example.com/`. WordPress asks for the database: enter what you have noted, and leave `localhost` as the host. Plugins, themes and updates then work without FTP, because the files belong to the user of the site.

6. **WP-Cron.** WordPress does what is due, such as posts for a later time, only when somebody opens a page. To have it done in time, put this line into `public/wp-config.php`, above the comment that says to stop editing:

   ```php
   define('DISABLE_WP_CRON', true);
   ```

   Then go to the tab **Cron**, choose **Fill the form for the WordPress cron**, and confirm the job with a code. It runs this every 5 minutes:

   ```sh
   php public/wp-cron.php
   ```

## Moving a site that exists

1. Do steps 1 to 3 from above. If the site uses the same database name as before, you have to change less later.
2. Export the database at the previous provider, for example with phpMyAdmin.
3. Set a password on the tab **Access** before you copy anything.
4. Copy the files into `public` over SFTP, all but `wp-config.php`. In a copy of that file, enter the name, the user and the password of the new database, with `localhost` as the host, and copy it last.
5. Copy the export into the directory of the site, not into `public`. Log in over SSH, read it with the command below, which deletes it if all of it was read. It asks for the password of the database:

   ```sh
   mariadb -u USER -p DATABASE < dump.sql && rm dump.sql
   ```

6. Look at the site, and then remove the password on the tab **Access**.

To look at the site before you change the DNS, add its name to the `hosts` file of your computer, with the address of the new server.

## Another name for the site

WordPress keeps its address in the database. After you have [given the site another name](sites.md#another-name-for-a-site), its links still lead to the old one. The page of the job shows the commands with your names in them. Log in over SSH and enter them. Here, `OLD` and `NEW` stand for the names, and `OLD` has a `\` before each dot:

```sh
curl -sSfLO https://raw.githubusercontent.com/wp-cli/builds/gh-pages/phar/wp-cli.phar
php wp-cli.phar --path=public search-replace '//OLD(?![\w-]|\.\w)' '//NEW' --regex --all-tables-with-prefix --skip-columns=guid
php wp-cli.phar --path=public cache flush
```

The first one fetches WP-CLI, the program of WordPress for the command line. The second one changes the address in all tables of this site, and says in how many places. With a large database that can take some minutes. The page has one such line for each name that WordPress can still know, such as the old one with `www.`. The last one empties the cache of WordPress, which keeps the address as well if you use [Redis](#a-faster-site-with-redis). Some page builders write addresses in another way and have a tool of their own for this.

**Do it at once if only `www.` comes or goes**, for example from `example.com` to `www.example.com`. WordPress then sends everybody back to the name that it knows, and the server to the new one, so nobody gets in until you have run the commands. A browser that was there meanwhile can remember this until its cache is emptied.

**If `WP_HOME` or `WP_SITEURL` stands in `wp-config.php`,** change the address there as well: it counts more than the one in the database.

**The commands are not enough for a network of sites (multisite).** That also has its domain without `//` in the tables `wp_blogs` and `wp_site`, and in `wp-config.php` as `DOMAIN_CURRENT_SITE`, and does not open until all of them have the new one.

If you restore the databases from a backup that is older than the new name, the old address is back. Then the same commands help again, except for the first one.

## Mails

**WordPress needs a plugin to send mails here.** By itself it hands them to a program of the server, `sendmail`, which does not work in a site, whatever the site reaches in the network. Mostly somebody who has lost his password notices it first: "The email could not be sent. Your site may not be correctly configured to send emails." The [log of PHP](logs.md) then has "mail() has sent nothing", also if you have installed a mail server such as Postfix, see [Mails](php.md#mails).

Install a plugin that sends mails over SMTP, and have it send a test mail:

- **With a mail provider,** enter the server, the port, the user and the password that he gives you. The site reaches him in the internet, so there is nothing to allow.
- **With a mail server on this server,** enter `127.0.0.1` and the port 25, without encryption, and turn off what the plugin calls "Auto TLS" or the like. A new site does not reach that port at first, see [What a site reaches](sites.md#what-a-site-reaches): open the tab **Network** of the site, unfold **Allow something else**, enter 25 as **A port of this server**, and confirm it with a code.

If the plugin says "Could not connect to SMTP host. Failed to connect to server", the port is not allowed yet or no mail server listens there. If it says something about a certificate or `stream_socket_enable_crypto`, "Auto TLS" is still on.

## A faster site with Redis

WordPress asks the database for the same things on every page. With [Redis](redis.md), it keeps the answers in the memory. That helps most where pages cannot be kept as a whole, for example in a shop or for visitors who are logged in.

1. On the tab **Redis** of the site, choose **Add**. The proposed settings are right for WordPress, and it needs only one.
2. Under **Use it in the site**, unfold **WordPress**, and copy the lines into `public/wp-config.php`, above the comment that says to stop editing.
3. Install the plugin **Redis Object Cache** in WordPress, and choose "Enable Object Cache" in its settings.

The plugin then says that it is connected. "Flush Cache" there empties the cache of this site and of no other one. Before you remove Redis from the site, turn the cache off in the plugin and take the lines out.

Redis keeps the answers of the database. A page cache keeps whole pages that are finished, so that WordPress does not even start for most visitors, and it recommends one under Site Health. The plugin Cache Enabler works here next to Redis, without any setting on the server. For a shop, enter the cookies of the cart in its settings, under "Cache Exclusions" and "Cookies", or visitors could see the cart of somebody else:

```text
/^(wp-postpass|wordpress_logged_in|comment_author|woocommerce_items_in_cart|wp_woocommerce_session)_?/
```

## Images and PDF files

WordPress recommends the extension imagick, which is not installed, but works without it. To add it, open the page **PHP**, unfold the line with the number of extensions below your PHP version, and choose **Add** beside imagick. All sites with this version get it. The question before that says what it means for a site that accepts uploads. It comes without Ghostscript: previews of PDF files are not made then, and pictures are not affected.

## If something does not work

- **WordPress asks for FTP data.** The files belong to another user than that of the site. Copy them with the login from the tab **SSH**, and not as the administrator of the server.
- **An upload is too large.** The limit is **Largest upload (MB)** on the tab **PHP**.
- **404 or 403 from nginx.** The public directory of the site is empty, or the files are in another one, for example in `public/wordpress`.
- **No mail arrives.** See [Mails](#mails).
- **"cURL error 7: Failed to connect to ... port ...: Could not connect to server".** A plugin needs another service on this server or in a private network, which a new site does not reach. The tab **Network** lists it under **Refused lately**, and you allow it there, see [If something is refused](sites.md#if-something-is-refused). WordPress itself needs nothing there: updates, plugins and the checks under Site Health work as they are.
- **A plugin wants to change `.htaccess`.** Such a file has no effect here. If the plugin offers directives for nginx, see [Directives for nginx](own-settings.md#directives-for-nginx).
- Everything else is in the log, see [Logs](logs.md).
