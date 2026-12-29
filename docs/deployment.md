# Deployments

A deployment brings a new version of your project to the server. This page shows how to do that with one command and without an interruption for visitors. It uses [Deployer](https://deployer.org), a free program that runs on your computer, and works for every PHP project. A [complete example for Laravel](#a-complete-example-for-laravel) is at the end. Replace `example.com` with your domain.

Deployer puts each version, called a release, into a directory of its own. `current` is a link to the one that visitors see:

```text
/var/www/example.com/
    current -> releases/2
    releases/1
    releases/2
    shared/
```

What has to survive a deployment, such as the settings and the uploads, is in `shared`. If a deployment fails halfway, visitors go on seeing the release from before.

## Preparing the site

1. **The site.** [Add it](sites.md#adding-a-site), and choose what it is. For Laravel, leave the public directory at `current/public`. For another project, enter `current` and behind it the directory that visitors may see, for example `current/public` or `current/web`. If the site exists, change that on the tab **Settings**.

2. **Your key.** On the tab **SSH**, add your public SSH key, and log in once with the command that the page then shows. All commands of the next steps are for this session.

3. **A key for the repository.** The server gets the code of a private repository by itself, and needs a key for that. Make one, press Enter at each question, and show its public half:

   ```sh
   ssh-keygen -t ed25519
   cat ~/.ssh/id_ed25519.pub
   ```

   Add this line to the repository as a deploy key that can only read. At GitHub, that is under "Settings" and "Deploy keys", without "Allow write access". Whoever breaks into the site can read the repository with it, so make a key for each site, and never use your own.

   Then see whether it works, with the address of your repository. The first time, this asks whether you trust the server of the repository:

   ```sh
   git ls-remote git@github.com:you/shop.git
   ```

   "Connection refused" for a git server on this server or in a private network means that the site does not reach it yet. Over HTTPS it is "Could not connect to server". Allow port 22 of this server, or the address of the git server with port 22, and for HTTPS port 443, on the tab **Network**, see [What a site reaches](sites.md#what-a-site-reaches).

4. **The settings of the project.** Put them into `shared` before the first deployment. For another project than Laravel, see [below](#for-another-project). For Laravel, that is the file `.env`. Without it, Deployer takes `.env.example`, which has the debug mode on, and every error shows visitors parts of your code and settings:

   ```sh
   mkdir -p shared
   nano shared/.env
   ```

   This is enough for a new project with a database from the tab **Databases**. On your computer, `php artisan key:generate --show` prints a value for `APP_KEY`:

   ```ini
   APP_NAME=Shop
   APP_ENV=production
   APP_KEY=base64:...
   APP_DEBUG=false
   APP_URL=https://example.com

   DB_CONNECTION=mariadb
   DB_HOST=localhost
   DB_DATABASE=the name of the database
   DB_USERNAME=its user
   DB_PASSWORD="its password"
   ```

   Use MariaDB and not SQLite: a database in the directory of a release stays behind with it. If the site has [Redis](laravel.md#a-cache-a-queue-and-sessions-in-redis), its lines belong into this file as well, and it goes on with every release. So do its [programs](programs.md), such as Horizon or a queue worker, which start again with the new code after each deployment.

### If the site is in use already

Deployer stops if `current` is a directory. Make it a link, and take over the settings and the uploads. These lines are for Laravel, and visitors notice nothing:

```sh
mkdir -p shared &&
cp current/.env shared/.env &&
cp -a current/storage shared/storage &&
ln -s previous previous && mv --exchange -T previous current
```

If one of them fails, the ones after it are not run, and nothing has changed for visitors. The last line makes a link and has it change places with the directory in one step, so `current` is there at every moment. What is uploaded between the third line and the first deployment is only in `previous/storage`. Delete `previous` once the new releases work.

## Preparing the project

1. Add Deployer to the project, on your computer:

   ```sh
   composer require --dev deployer/deployer
   ```

2. Put the file `deploy.php` next to `composer.json`. Take [the example](#a-complete-example-for-laravel), and change four things in it: the address of the repository, the server, the user and the path. The server and the user are in the command on the tab **SSH**: the user is before the `@`, and the server behind it.

3. By itself, the server has no Node.js, so the example builds the files for the browser on your computer, and uploads them. That needs `npm` and `rsync` there, and the file `package-lock.json` in the project, which `npm install` makes. If the project has no such files for the browser, remove the task `build` and the line with `after` below it.

4. Commit all of this, and push it.

## Deploying

Push your changes first, because the server takes the code from the repository. Then run this in the directory of the project:

```sh
vendor/bin/dep deploy
```

The files for the browser come from your computer, so have the same version there. If the change is a risky one for the database, choose **Back up now** on the tab **Backups** of the site before.

### Going back

This makes the release from before the present one again, within seconds:

```sh
vendor/bin/dep rollback
```

`vendor/bin/dep releases` lists the releases. This goes back to a certain one, here to the third:

```sh
vendor/bin/dep rollback -o rollback_candidate=3
```

Going back does not undo what a deployment has changed in the database. If the old code cannot work with that, [restore the databases](backups.md#restoring-a-site) from the backup as well. What visitors have done since that backup was made is lost with that.

## Why the reload comes last

`simple-panel site reload` is a command that the user of every site with PHP can run. It has the PHP of this site begin anew, and prints `PHP of this site has been reloaded.` If the site has [programs](programs.md), it restarts those as well, and names them in a second line: `Programs that start again with the new files, each once it has finished what it is doing: queue.` The example runs it after each deployment and each rollback. You can also run it in an SSH session or in a cron job.

PHP keeps the code of each file in its memory. Every release has new files, and those of earlier ones stay there until PHP is reloaded. After many deployments the memory is full, and the site becomes slow without any message. Visitors see the new release also without `simple-panel site reload`, but then this comes nearer each time.

- **Requests that PHP is answering have up to 10 seconds to end.** New ones wait for that long. What takes longer is cut off.
- **These requests still use the release from before.** So keep at least two releases. The example keeps five.
- **A busy site can answer some requests with an error.** 128 requests can wait. With more than about 13 per second for PHP, that is not enough if one request needs the whole 10 seconds just then.
- **If somebody has changed the PHP configuration of the site by hand,** running requests may be cut off at once. The tab **Overview** says whether that is so, and **Apply the settings again** ends it. What was changed there by hand is lost then, and no copy of it is kept.
- **Programs finish their job first.** The deployment does not wait for that. A worker that is at a job of ten minutes does it with the release from before, and starts again after it with the newest one, also if you have deployed three times meanwhile. If your jobs take that long, keep enough releases, so that the one that it still uses is not deleted.
- **Some programs may go on.** One without the tick at **Restart it for new code** [has nothing to do with the project](programs.md#a-program-that-deployments-leave-alone), and `simple-panel site reload` leaves it alone. One that is [paused](#a-deployment-that-has-to-stop-the-queue) stays so, and `simple-panel site reload` names it in a line of its own.
- **It is only about PHP and programs.** It does not clear a cache of the project, and does not end cron jobs.

Without Deployer, for example if you write files over those of before with `git pull` or SFTP, you do not need it: PHP notices a changed file within seconds. If another tool makes releases, let it do what Deployer does at the end:

```sh
ln -s releases/2 next && mv -T next current && simple-panel site reload
```

## A complete example for Laravel

```php
<?php

namespace Deployer;

require 'recipe/laravel.php';

// With PHP 8.6 on this computer, Deployer 8.0.5 would stop at the upload without this line.
error_reporting(E_ALL & ~E_DEPRECATED);

set('repository', 'git@github.com:you/shop.git');

host('example.com')
    ->set('remote_user', 'sp_example_com_0123ab')
    ->set('deploy_path', '/var/www/example.com');

// How many releases stay on the server. Never fewer than 2.
set('keep_releases', 5);

// PHP runs as the user of the site, so nobody else has to write there.
set('writable_mode', 'chmod');

desc('Builds the files for the browser on this computer, and uploads them');
task('build', function () {
    runLocally('npm ci');
    runLocally('npm run build');
    upload('public/build/', '{{release_path}}/public/build/');
});
after('deploy:update_code', 'build');

// Laravel would also end Horizon, but cannot reach it from here. simple-panel site reload restarts it.
task('artisan:reload', artisan('reload --except=horizon:terminate', ['min' => '12.41']));

desc('Reloads the PHP of the site, and restarts its programs');
task('site:reload', function () {
    run('simple-panel site reload');
});
after('deploy', 'site:reload');
after('rollback', 'site:reload');

// A deployment that has failed is not in the way of the next one, and a rollback leaves its release out.
desc('Marks the release of a deployment that has failed');
task('deploy:mark_failed', function () {
    run('cd {{deploy_path}} && if [ -h release ]; then touch release/BAD_RELEASE; fi');
});
after('deploy:failed', 'deploy:mark_failed');
after('deploy:failed', 'deploy:unlock');
```

After the first deployment, add the cron job for the scheduler and the program for the queue, see [the last two steps for Laravel](laravel.md#from-an-empty-site-to-laravel), or [Horizon](laravel.md#horizon).

If you have a `deploy.php` from an earlier version of this page, change its last step: the command `site-reload` is called `simple-panel site reload` now, and the earlier one is gone. It may also have two lines with `artisan:queue:restart`. They are only needed as long as a [cron job does the queue](laravel.md#if-a-cron-job-does-the-queue-so-far), and do no harm otherwise.

### A deployment that has to stop the queue

You only need this if a migration changes the database in a way that the code from before cannot work with, for example if it renames a column. Without it, a job that is at work during the migration can fail or write something wrong, because its code is that of the release from before. The new code only comes to the queue at the end, and `php artisan down` alone does not wait for a job that has begun.

Add this to `deploy.php`. If your program is not called `queue` on the tab **Programs**, for example because it is Horizon, change the first line:

```php
set('queue_program', 'queue');
set('pause', false);

desc('Has the queue finish its present job and stop, and shows visitors that the site is being changed');
task('site:pause', function () {
    if (get('pause')) {
        // The present job may take an hour. Deployer would give up after five minutes.
        run('simple-panel program stop {{queue_program}}', timeout: 3600);
        invoke('artisan:down');
    }
});
before('artisan:migrate', 'site:pause');

desc('Starts the queue again, and lets visitors in');
task('site:resume', function () {
    // After an ordinary deployment there is nothing to start, and this does nothing.
    run('simple-panel program start --if-paused {{queue_program}}');
    invoke('artisan:up');
});
after('site:reload', 'site:resume');
```

Nothing changes for an ordinary deployment. For one with such a migration, run this:

```sh
vendor/bin/dep deploy -o pause=yes
```

This is what happens then, in this order: the queue finishes its present job and stops, visitors get a page that says "Service Unavailable", the migrations run, the new release takes the place of the old one, the queue starts with the new code, and visitors are let in again. New jobs wait in the queue meanwhile, and none is lost.

**If the deployment fails in between, the queue stays paused and the page stays,** because nobody knows whether the code from before can work with the database as it is then. The tab **Programs** and the dashboard say that the program is paused. Choose one of these:

- **Repair it and deploy again,** with or without `-o pause=yes`. At the end, everything runs again.
- **Go back to how it was.** [Restore the databases](backups.md#restoring-a-site) if a migration has changed something already. Then this lets the queue and the visitors in again, with the release from before:

  ```sh
  vendor/bin/dep site:resume
  ```

Without Deployer, these are the lines for the session on the server, here for a project whose files you replace in place. Choose **Back up now** on the tab **Backups** of the site before. Copy all of it at once, with the brackets and `set -e`: they have everything stop at the first error, or a migration that fails would be followed by visitors and jobs.

```sh
(
set -e
simple-panel program stop queue
cd current
php artisan down
git pull
php ../composer.phar install --no-dev
php artisan migrate --force
simple-panel site reload
simple-panel program start queue
php artisan up
)
```

If one of the lines fails, those after it are not run, and the last message says why. If it is one after `php artisan down`, the queue stays paused, and visitors go on seeing the page. If it is one before, visitors notice nothing, but the queue can be paused already. Then choose one of these:

- **Repair it, and run all of it again.** What is paused or closed already is no error.
- **Go back to how it was.** [Restore the files and the databases](backups.md#restoring-a-site) from the backup, so that both fit each other. That leaves the queue paused, so start it with `simple-panel program start queue`. If visitors still see the page, run `php current/artisan up`.

### For another project

Replace `recipe/laravel.php` with `recipe/composer.php`, or with `recipe/common.php` if the server does not have to install anything with Composer. Remove the line with `artisan` and the one above it, and `build` if you do not need it. Then name the files and directories that have to survive a deployment, for example:

```php
set('shared_files', ['config.php']);
set('shared_dirs', ['public/uploads']);
```

They are in `shared` under the same names. Put the files there before the first deployment, here `shared/config.php`.

## If a deployment does not work

A deployment that stops before the end has changed nothing for visitors, except maybe in the database. `vendor/bin/dep deploy -v` shows every command and what it says.

- **"Deploy locked by":** another deployment is running, or one was cut off, for example because your computer has lost the connection. If you are sure that none is running, `vendor/bin/dep deploy:unlock` removes the lock.
- **"There is a directory (not symlink) at":** see [If the site is in use already](#if-the-site-is-in-use-already).
- **"Can't detect http user name":** the line with `writable_mode` is missing in `deploy.php`.
- **"Permission denied (publickey)":** if `git` says it, the repository does not know the key of the site. Try the command with `git ls-remote` from above. Otherwise your own key is not on the tab **SSH**.
- **A warning about `unzip`:** it does no harm.
- **Only `site:reload` has failed:** the new release is there already. The message says why, and `vendor/bin/dep site:reload` tries it again.
- **A change in `shared/.env` has no effect:** the deployment keeps a copy of the settings in the release. Run `php current/artisan config:cache`.
- **An error that names Redis since you have added it:** the lines from the tab **Redis** belong into `shared/.env`, and the one for `config/database.php` into the project, which you then deploy.
- **The queue still does what the old code did:** its worker has a long job, or the deployment has not come to `site:reload`. The tab **Programs** says which.
- **Visitors get "Service Unavailable", or the queue is "Paused":** a deployment with a pause has failed. See [A deployment that has to stop the queue](#a-deployment-that-has-to-stop-the-queue).
- **`simple-panel program stop` says that the program was started before the panel was updated:** run `simple-panel site reload` in an SSH session once, and deploy again.
- **`site-reload: command not found`:** the command is called `simple-panel site reload` now. Change it in `deploy.php`. The new release is there already, so run the new command once in an SSH session.
- **Visitors get an error since the deployment:** go back with `vendor/bin/dep rollback`, and look at the tab **Logs**.
