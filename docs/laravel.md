# Laravel

The panel prepares a site for Laravel, but does not install it. These are the steps from an empty site to one that works. Replace `example.com` with your domain.

Point the DNS of the domain to the server first. The site then gets its certificate from Let's Encrypt by itself. Until then, browsers warn about the one that the server has made.

If you want to use Deployer from the beginning, do steps 1 and 2, and then go on with [Deployer](#deployer).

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

7. **Scheduler.** Go to the tab **Cron**, choose **Fill the form for the Laravel scheduler**, and confirm the job with a code. It runs this every minute, and is started even if the previous run is still going, so a task that takes some minutes does not hold up the others:

   ```sh
   php current/artisan schedule:run
   ```

   A task that must not run twice at the same time needs `withoutOverlapping()` in the project.

8. **Queue.** Add a second job that runs every minute. It does what is in the queue and ends. Leave **Start it even if the previous run is still going** off, so that one that is still at work is not started again:

   ```sh
   php current/artisan queue:work --stop-when-empty
   ```

The panel installs no Redis server, and no program of a site runs all the time. So keep the queue in the database, and let the job above work on it.

## A new version of the project

Log in over SSH. If the project comes from git, this brings the newest version:

```sh
cd current
php artisan down
git pull
php ../composer.phar install --no-dev
php artisan migrate --force
php artisan up
```

## Deployer

[Deployer](https://deployer.org) runs on your computer, puts each version of the project into a directory of its own, and makes `current` a link to the newest one. It works with the login of the site, but needs three things.

1. **The way in which it sets permissions.** Add this to `deploy.php`. Without it, the deployment stops with "Can't detect http user name":

   ```php
   set('writable_mode', 'chmod');
   ```

   The host in `deploy.php` needs the user name from the tab **SSH**, and `/var/www/example.com` as the `deploy_path`.

2. **No directory with the name `current`.** Deployer stops if there is one, and the steps above make one. If the site has it, rename it. Until the first deployment has ended, visitors see an error:

   ```sh
   mv current previous
   ```

3. **The file `shared/.env`, before the first deployment.** Otherwise Deployer takes `.env.example`, which has the debug mode on, and every error shows visitors parts of your code and settings. If the site ran without Deployer before, take over its settings and uploads:

   ```sh
   mkdir -p shared
   cp previous/.env shared/.env
   cp -a previous/storage shared/storage
   ```

   For a new site, write the file yourself, with the lines of steps 5 and 6. It also needs an `APP_KEY`, which `php artisan key:generate --show` prints on your computer:

   ```sh
   mkdir -p shared
   nano shared/.env
   ```

Use MariaDB and not SQLite, unless its file is in `shared`: each version has a directory of its own, and a database in it stays behind.

**A private repository.** Log in over SSH as the site and run `ssh-keygen -t ed25519` there, without a passphrase. Add the content of `~/.ssh/id_ed25519.pub` to the repository as a key that can only read. Whoever breaks into the site can read the repository with it, so use a key for each site.

**A deployment that has failed** can leave a lock, and the next one then stops. `dep deploy:unlock` on your computer removes it.

**If the site becomes slow after many deployments,** restart its PHP on the page **Server** under **Services**. PHP keeps the code of the earlier versions in its memory until then.

Once the site works, delete `previous`.

## If something does not work

- **500, or an empty page.** Look at `storage/logs/laravel.log` in the project, and at the tab **Logs**.
- **404 or 403 from nginx.** The public directory of the site is empty, or the project is in another one. The tab **Overview** says which one it is.
- **An upload is too large.** The limit is **Largest upload (MB)** on the tab **PHP**.
- **A command says that a PHP extension is missing.** See [Extensions](php.md#extensions).
- **A setting in `.env` has no effect.** Run `php current/artisan config:clear`.
