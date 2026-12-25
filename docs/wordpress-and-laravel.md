# WordPress and Laravel

The panel prepares a site for WordPress or Laravel, but does not install either of them. This page has the steps from an empty site to one that works. Replace `example.com` with your domain.

Point the DNS of the domain to the server first. The site then gets its certificate from Let's Encrypt by itself. Until then, browsers warn about the one that the server has made.

## WordPress

1. **The site.** Open **Sites**, choose **Add site**, enter the domain and choose **WordPress**.

2. **Your key.** On the tab **SSH** of the site, add your public SSH key. The page then shows the command with which you log in.

3. **The database.** On the tab **Databases**, create one. Note its name, its user and the password, which is only shown once.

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

   Then add a job on the tab **Cron** that runs every 5 minutes, with this command:

   ```sh
   cd public && php wp-cron.php
   ```

WordPress recommends the extension imagick, which is not installed, but works without it. To add it, open the page **PHP**, choose imagick beside your PHP version under **Extensions**, and choose **Add**. All sites with this version get it. Read there first what it means for a site that accepts uploads. It comes without Ghostscript: previews of PDF files are not made then, and pictures are not affected.

If the site was made with another public directory than `public`, use that one in the commands.

## Laravel

1. **The site.** Open **Sites**, choose **Add site**, enter the domain and choose **Laravel**. Leave the public directory at `current/public`: the project goes into the directory `current`, and visitors see only what is in its `public`.

2. **Your key.** On the tab **SSH** of the site, add your public SSH key. The page then shows the command with which you log in.

3. **Composer.** Log in with that command. You are in the directory of the site. Every site has a Composer of its own, which uses the PHP version of the site:

   ```sh
   curl -sS https://getcomposer.org/installer | php
   ```

4. **The project.** For a new one:

   ```sh
   php composer.phar create-project laravel/laravel current
   ```

   For one that you have in git, with its address in place of the one here:

   ```sh
   git clone https://github.com/laravel/laravel.git current
   cd current
   php ../composer.phar install --no-dev
   cp .env.example .env
   php artisan key:generate
   cd ..
   ```

   **Do step 5 right after this.** Until then, the project runs with the settings for developers, and every error shows visitors parts of its code and settings. If you cannot go on at once, set a password on the tab **Access** first.

   The server has no Node.js. Build the files for the browser on your computer and copy `public/build` to the server.

5. **The settings.** Change these lines in `current/.env`. Otherwise visitors see the details of every error:

   ```ini
   APP_ENV=production
   APP_DEBUG=false
   APP_URL=https://example.com
   ```

6. **The database.** A new project uses SQLite, which needs nothing else. For MariaDB, create a database on the tab **Databases**, and change these lines in `current/.env`. Remove the `#` before them:

   ```ini
   DB_CONNECTION=mariadb
   DB_HOST=localhost
   DB_PORT=3306
   DB_DATABASE=the name of the database
   DB_USERNAME=its user
   DB_PASSWORD="its password"
   ```

   Then create the tables, and make the directory for uploads public if the project has one:

   ```sh
   php current/artisan migrate --force
   php current/artisan storage:link
   ```

7. **Scheduler and queue.** Add two jobs on the tab **Cron** that run every minute. The first is the scheduler. The second does what is in the queue and ends; one that is still at work is not started again:

   ```sh
   php current/artisan schedule:run
   php current/artisan queue:work --stop-when-empty
   ```

Deployment tools such as Deployer work as well. They log in as the user of the site and make `current` a link to the present release.

## If something does not work

- **The tab Logs** has the errors of PHP and nginx. Those of Laravel are in `current/storage/logs`.
- **404 Not Found or 403 Forbidden** from nginx: the public directory of the site is empty, or the files are in another one. The page of the site says which one it is.
- **An upload is too large:** the limit is on the tab **PHP**.
- **Directives for nginx of your own**, for example for a caching plugin: see [Settings of your own](../README.md#settings-of-your-own).
