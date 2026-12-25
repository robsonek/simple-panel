# Laravel

The panel prepares a site for Laravel, but does not install it. These are the steps from an empty site to one that works. Replace `example.com` with your domain.

This is the short way, in which you change the project directly on the server. For a project that you work on, use [Deployments](deployment.md): one command on your computer then brings a new version to the server, without an interruption for visitors, and another one goes back. If you want that from the beginning, do steps 1 and 2 here, create the database of step 6, go on with that page, and come back for steps 7 and 8.

Point the DNS of the domain to the server first. The site then gets its certificate from Let's Encrypt by itself. Until then, browsers warn about the one that the server has made.

## From an empty site to Laravel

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

   For one that you have in git, with its address in place of the one here. A private repository needs [a key of the site](deployment.md#preparing-the-site) first:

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

7. **Scheduler.** Go to the tab **Cron**, choose **Fill the form for the Laravel scheduler**, and confirm the job with a code. It runs this every minute, and is started even if the previous run is still going, so a task that takes some minutes does not hold up the others:

   ```sh
   php current/artisan schedule:run
   ```

   A task that must not run twice at the same time needs `withoutOverlapping()` in the project.

8. **Queue.** Add a second job that runs every minute. It does what is in the queue and ends. Leave **Start it even if the previous run is still going** off, so that one that is still at work is not started again:

   ```sh
   php current/artisan queue:work --stop-when-empty
   ```

The panel installs no Redis server, and no program of a site can run all the time in this version. So Horizon, Octane and Reverb do not work. Keep the queue in the database, and let the job above work on it.

## A new version of the project

Log in over SSH. If the project comes from git, this brings the newest version. Visitors see a page that says so for as long as it takes:

```sh
cd current
php artisan down
git pull
php ../composer.phar install --no-dev
php artisan migrate --force
php artisan queue:restart
php artisan up
```

`queue:restart` has a worker of the queue end after its present job, because it still has the old code. The cron job starts a new one. For updates without an interruption, see [Deployments](deployment.md#if-the-site-is-in-use-already).

## If something does not work

- **500, or an empty page.** Look at `storage/logs/laravel.log` in the project, and at the tab **Logs**.
- **404 or 403 from nginx.** The public directory of the site is empty, or the project is in another one. The tab **Overview** says which one it is.
- **An upload is too large.** The limit is **Largest upload (MB)** on the tab **PHP**.
- **A command says that a PHP extension is missing.** See [Extensions](php.md#extensions).
- **A setting in `.env` has no effect.** Run `php current/artisan config:clear`.
