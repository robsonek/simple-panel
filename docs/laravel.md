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

   By itself, the server has no Node.js. Build the files for the browser on your computer and copy `public/build` to the server.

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

   If the project needs PostgreSQL, choose that as the **Kind** of the database. PHP needs the extension **pgsql** for it: the tab says so if it is missing, and leads to the page where you add it. The lines are these then:

   ```ini
   DB_CONNECTION=pgsql
   DB_HOST=127.0.0.1
   DB_PORT=5432
   DB_DATABASE=the name of the database
   DB_USERNAME=its user
   DB_PASSWORD="its password"
   ```

   Then create the tables, and make the directory for uploads public if the project has one:

   ```sh
   php current/artisan migrate --force
   php current/artisan storage:link
   ```

7. **The scheduler.** Go to the tab **Cron**, choose **Fill the form for the Laravel scheduler**, and confirm the job with a code. It runs this every minute, and is started even if the previous run is still going, so a task that takes some minutes does not hold up the others:

   ```sh
   php current/artisan schedule:run
   ```

   A task that must not run twice at the same time needs `withoutOverlapping()` in the project.

8. **The queue.** Go to the tab **Programs**, choose **Fill the form for a queue worker**, and confirm the program with a code. It runs this all the time:

   ```sh
   php current/artisan queue:work --max-time=3600
   ```

   It does one job after the other, wherever the project keeps its queue, and begins anew every hour so that it never needs too much memory. If two jobs are to be done at the same time, add a second one. For more than that, use [Horizon](#horizon).

The page about [programs](programs.md) says what happens to a job when the code changes, and what to do if a program is broken. Octane and Reverb do not work, because a site cannot choose a port to listen on.

### If a cron job does the queue so far

A cron job can do that as well: `php current/artisan queue:work --stop-when-empty`. With the program, a new job begins at once and not within a minute. To change from one to the other:

1. Add the program as in step 8, and see that it is "Running".
2. On the tab **Cron**, open **Output and more** below the job, and choose **Disable**. It starts no more, but a run that is going on may finish its work.
3. Once that has ended, and the tab has no button **Stop** for it any more, choose **Delete**. Do not do that earlier: a deletion cuts off what the job is doing.

Meanwhile, both can work at the same time. Each of them takes other jobs from the queue, so none is done twice.

## A cache, a queue and sessions in Redis

A new project has all of them in the database, which is enough for most. [Redis](redis.md) is faster, and takes that work away from the database.

1. On the tab **Redis** of the site, choose **Add**. This one is for the cache. For the queue and the sessions, add a second one after that: the panel proposes **Refuse new data** for it, so that neither jobs nor sessions disappear.
2. Under **Use it in the site**, unfold "Laravel". There are the lines for `current/.env`. They take the place of those with the same names. With two, there is one more line for `config/database.php`.
3. If the project keeps its settings in a cache, make that anew:

   ```sh
   php current/artisan config:cache
   ```

**With only one Redis, look at the warning above the lines.** Whatever is set to `redis` in `.env` lands in it. In one that removes data, sessions and jobs can disappear, and in one that refuses new data, a large cache keeps new jobs out.

Visitors have to log in once more after the change. Jobs that wait in the database stay there, so let the queue become empty first. After that, `php current/artisan cache:clear` empties only the cache. A queue worker on the tab **Programs** needs the new settings as well: run `simple-panel site reload`.

### Without Redis again

Let the queue become empty first. In `current/.env`, set `CACHE_STORE`, `SESSION_DRIVER` and `QUEUE_CONNECTION` back to `database`, or to what the project had before, and take out the lines that begin with `REDIS_`. Run `php current/artisan config:cache`, or the site goes on asking for Redis, and `simple-panel site reload`, so that its programs do not either. On the tab **Programs**, switch Horizon off, delete it once it is "Off", and add a queue worker instead. Then remove Redis on the tab.

## Horizon

[Horizon](https://laravel.com/docs/horizon) does the jobs of the queue with as many workers as there is work for, and has a page that shows them. It needs the queue in Redis.

1. [Add Redis](#a-cache-a-queue-and-sessions-in-redis) to the site, with one that refuses new data for the queue, and see that `.env` has `QUEUE_CONNECTION=redis`.
2. Add Horizon to the project. If you use [Deployments](deployment.md), run `composer require laravel/horizon` and `php artisan horizon:install` on your computer, commit what has changed, and deploy it. Otherwise, this is for the server:

   ```sh
   cd current
   php ../composer.phar require --update-no-dev laravel/horizon
   php artisan horizon:install
   cd ..
   ```

3. If the project keeps its settings in a cache, make that anew with `php current/artisan config:cache`.
4. On the tab **Programs** of the site, unfold **Add a program** if it is folded, choose **Fill the form for Horizon**, and confirm it with a code. It runs this all the time:

   ```sh
   php current/artisan horizon
   ```

5. If there is a queue worker on the tab, Horizon does its work now. Take out the tick at **Runs** on its page, so that it finishes its present job, and delete it once it is "Off". A cron job for the queue goes [in the same way](#if-a-cron-job-does-the-queue-so-far).

The page of Horizon is `/horizon`. With `APP_ENV=production`, nobody can open it, not even you, before you have said who may: `app/Providers/HorizonServiceProvider.php` has the place for that, and expects the e-mail addresses of users who can log in to the site.

`config/horizon.php` says how many workers there are. Each needs the memory of a PHP process, and all of them share the memory of the site.

You never need `horizon:terminate`: `simple-panel site reload` and **Restart** do the same, and wait for the jobs. Leave `fast_termination` in `config/horizon.php` as it is, which is off.

## Mails

A new project sends no mails. It has `MAIL_MAILER=log` in `.env` and writes them into `storage/logs/laravel.log`, also those about a lost password, and nobody sees an error.

**With a mail provider,** set `MAIL_MAILER=smtp`, and `MAIL_HOST`, `MAIL_PORT`, `MAIL_USERNAME` and `MAIL_PASSWORD` to what he gives you. The site reaches him in the internet, so there is nothing to allow.

**With a mail server on this server,** such as Postfix, put these lines in place of all that begin with `MAIL_`, except for `MAIL_FROM_ADDRESS` and `MAIL_FROM_NAME`:

```ini
MAIL_MAILER=smtp
MAIL_URL="smtp://127.0.0.1:25?auto_tls=false"
```

Without `auto_tls=false`, Laravel wants a certificate for `127.0.0.1`, which no mail server has. A new site does not reach that port at first: open the tab **Network** of the site, unfold **Allow something else**, enter 25 as **A port of this server**, and confirm it with a code. Until then, `storage/logs/laravel.log` has "Unable to connect to 127.0.0.1:25 (Connection refused)". A mail that the queue was to send has failed then, and `php current/artisan queue:retry all` does all failed jobs again.

`MAIL_MAILER=sendmail` does not work in a site. After each change of `.env`, run `php current/artisan config:clear` and `simple-panel site reload`.

## PDF files with a browser

A package such as Browsershot has Chromium print a page. That works in a site, and nothing has to be allowed in the network for it. The server needs Chromium and Node.js, which the administrator installs once for all sites:

```sh
sudo apt-get install chromium nodejs npm
```

Then log in to the site. The first line goes into its directory and not into `current`, so that it stays with each new release. Chromium is there already and is not downloaded again. Version 24 of Puppeteer is the last one that is made for the Node.js of Debian 13:

```sh
PUPPETEER_SKIP_DOWNLOAD=1 npm install puppeteer@24
cd current
php ../composer.phar require --update-no-dev spatie/browsershot
cd ..
```

If you use [Deployments](deployment.md), run only the first line there, and `composer require spatie/browsershot` on your computer.

The project has to say where Chromium is, and that it starts without a sandbox of its own, because it cannot make one here:

```php
Browsershot::url('https://example.com/invoice/1')
    ->setChromePath('/usr/bin/chromium')
    ->noSandbox()
    ->preventUnsuccessfulResponse()
    ->save(storage_path('app/invoice.pdf'));
```

- **Without `noSandbox()`,** the error is "No usable sandbox!".
- **Without `preventUnsuccessfulResponse()`,** a page that shows an error becomes a PDF of that error.
- **The browser is not logged in.** For a page that only a customer may see, it prints the page for the login. Give it the finished page instead, with `Browsershot::html(view('invoice', ['invoice' => $invoice])->render())` in place of the first line.
- **Make PDF files in the queue.** Each one starts a whole browser, and one of a page of the same site needs a second process of PHP while the first one waits.
- **Print only pages of your own.** A strange page that breaks into the browser gets everything that the site has.
- **For Chinese, Japanese or Korean,** the administrator also installs `fonts-noto-cjk`.

## Jobs that take long

Laravel itself ends a job after 60 seconds, whatever the panel does. For a longer one, three numbers have to fit together, each larger than the one before:

1. **The time of the job:** `timeout` in `config/horizon.php`, or `--timeout=300` in the command of the queue worker. A job can have its own with `public $timeout = 300;` in its class. But Horizon waits only as long as its `config/horizon.php` says when it has to end, and then cuts off whatever still runs. So enter the time of your longest job there in any case.
2. **When it counts as lost:** `retry_after` in `config/queue.php` for the connection that you use. If this is less than the job needs, a second worker begins it while the first one is still at it, and it is done twice. A new project has 90 seconds.
3. **The time to finish on the tab Programs,** which is 10 minutes unless you change it. Otherwise a deployment can cut the job off.

## A new version of the project

Log in over SSH. If the project comes from git, this brings the newest version. Visitors see a page that says so for as long as it takes. Copy all of it at once, with the brackets and `set -e`, which have it stop at the first error:

```sh
(
set -e
cd current
php artisan down
git pull
php ../composer.phar install --no-dev
php artisan migrate --force
php artisan up
simple-panel site reload
)
```

If one of the lines after `php artisan down` fails, for example a migration, visitors go on seeing the page, because the project may not fit its database then. The last message says why. Repair that and run all of it again, or [restore the files and the databases](backups.md#restoring-a-site) from a backup. If nothing was changed yet, `php current/artisan up` lets visitors in again.

`simple-panel site reload` has the queue worker or Horizon start again after its present job, because it still has the old code. For updates without an interruption, see [Deployments](deployment.md#if-the-site-is-in-use-already).

If the migrations change something that a job at work still needs, have the queue stop before: [A deployment that has to stop the queue](deployment.md#a-deployment-that-has-to-stop-the-queue) has the lines for that, with Deployer and without.

## Another name for the site

After you have [given the site another name](sites.md#another-name-for-a-site), change the address in the line `APP_URL` of the file `.env` of the project. Links in mails and those that jobs make come from it. Then log in over SSH and enter:

```sh
php current/artisan config:clear
simple-panel site reload
```

## If something does not work

- **500, or an empty page.** Look at `storage/logs/laravel.log` in the project, and at the tab **Logs**.
- **404 or 403 from nginx.** The public directory of the site is empty, or the project is in another one. The tab **Overview** says which one it is.
- **"Connection refused" or "Could not connect to server", with an address of this server or of a private network.** A new site does not reach other services there. The tab **Network** lists it under **Refused lately**, and you allow it there, see [If something is refused](sites.md#if-something-is-refused). For the mail server on this server, see [Mails](#mails). The databases on the tab **Databases**, the Redis on the tab **Redis** and everything in the internet need nothing. For a database that you have set up yourself, see [Other databases](databases.md#other-databases).
- **Nobody gets a mail, and there is no error.** See [Mails](#mails).
- **An upload is too large.** The limit is **Largest upload (MB)** on the tab **PHP**.
- **A command says that a PHP extension is missing, or "could not find driver".** See [Extensions](php.md#extensions). For PostgreSQL, that is **pgsql**.
- **A setting in `.env` has no effect.** Run `php current/artisan config:clear`.
- **Jobs wait and nothing does them.** Look at the tab **Programs**: a queue worker or Horizon has to be "Running" there. "Paused" means that a deployment has stopped it and not started it again, and `simple-panel program start` with its name does that. If the queue is in Redis, a worker for another connection does not see its jobs, so run `simple-panel site reload` after each change of `.env`.
- **`/horizon` says 403.** See [Horizon](#horizon): nobody was allowed to open it yet.
- **`/horizon` says that Horizon is inactive.** Its program does not run or is paused, or it uses another Redis than the site. Run `php current/artisan config:cache` and `simple-panel site reload`.
- **An error that names Redis.** See [If something does not work](redis.md#if-something-does-not-work).
