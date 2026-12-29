# PHP without Sury

The PHP of all sites comes from [packages.sury.org](https://packages.sury.org/php/), because that has several versions next to each other. Debian 13 itself has only PHP 8.4, which gets security updates from Debian. This page describes how to change to that one if Sury stops working for good.

**Only a site that runs with PHP 8.4 can take this way.** A new server and a new site begin with PHP 8.5, which Debian 13 does not have, so such a site has to go back to 8.4 first, and its code has to work with that. If this way out matters to you for a site, choose 8.4 for it now, while everything works: install 8.4 on the page **PHP** if it is not there, and choose it when you add the site, or under **Settings**. PHP itself supports 8.4 until the end of 2028, and Debian takes care of its own package for as long as it supports Debian 13.

**First of all: nothing breaks if Sury cannot be reached.** The PHP that is installed goes on working. It only gets no updates, and no other version can be installed. The page **Server** says so. Wait for some days before you do any of this.

## What you need to know before

- Only PHP 8.4 is left afterwards. A site with a later one, such as the 8.5 of new sites, has to go back to it, and one with an earlier version has to be made ready for it. A site that cannot run with 8.4 has to move to another server.
- Debian has the same packages as the panel installs from Sury, with the same extensions. If more extensions were added, on the page **PHP** or on the server, see step 4.
- **Do not run `sudo simple-panel setup` afterwards**, until a version of the panel no longer needs Sury: the setup adds the source of Sury again and stops with an error if that does not answer. Updates of the panel, the backups and everything on its pages work without it, except for the installation of PHP versions and of their extensions.
- From then on the dashboard warns that the repository of PHP was changed, and recommends just that setup. Leave it: the warning is right, and this is what you wanted.
- A restore of a site that still exists keeps its present version. A site that does not exist any more, and used another version than 8.4 when the backup was made, cannot be restored: the restore wants to install that version from Sury and fails. Create the site with PHP 8.4 instead, and take the files and databases from the backup, see [Reading a backup without the panel](recovery.md#reading-a-backup-without-the-panel).

## The change

1. Make a backup: `sudo simple-panel backup run`

2. In the panel, choose PHP 8.4 for every site under **Settings**, and look at each site. The page **PHP** shows which sites use which version. If it does not list 8.4, install it now, as long as Sury still works; if it does not, see [below](#if-php-84-is-not-installed). Then remove all other versions on the page **PHP**.

3. Turn the source off, and make sure that the other sources work:

   ```sh
   sudo mv /etc/apt/sources.list.d/simple-panel-sury.sources /root/
   sudo apt update
   ```

4. See what is installed from Sury. For each of these packages, `apt-cache madison NAME` has to show a version of Debian. If it shows none, remove that package with `sudo apt remove NAME`:

   ```sh
   sury=$(dpkg-query -W -f '${db:Status-Status} ${Package} ${Version}\n' | awk '$1 == "installed" && /debsuryorg/ {print $2}')
   echo $sury
   ```

5. In the same terminal, take the packages of Debian in their place. Their versions are lower, which apt only accepts with the first command:

   ```sh
   printf 'Package: %s\nPin: release o=Debian\nPin-Priority: 1001\n' "$(echo $sury)" | sudo tee /etc/apt/preferences.d/php-from-debian.pref
   sudo apt install --allow-downgrades $sury
   sudo rm /etc/apt/preferences.d/php-from-debian.pref
   ```

   Read the list before you confirm: it must not remove anything. If apt asks about a file in `/etc/php`, keep your version only if you have changed that file yourself.

6. Check the result. The first command must print nothing, and the second one a version with `deb13`:

   ```sh
   dpkg-query -W -f '${db:Status-Status} ${Package} ${Version}\n' | grep '^installed.*debsuryorg'
   dpkg-query -W php8.4-fpm
   ```

   The panel restarts the PHP of the sites by itself within a few minutes. Look at each site then.

If something goes wrong, put the source back with `sudo mv /root/simple-panel-sury.sources /etc/apt/sources.list.d/` and run `sudo apt update && sudo apt full-upgrade`. As long as Sury answers, that brings its packages back.

## If PHP 8.4 is not installed

That is so on every server that was set up with version 0.1.1 or later, unless somebody has installed it on the page **PHP**. The panel cannot install it without Sury, but it uses one that you install yourself. It works next to the versions that are still there from Sury, so you can change the sites one after the other. Do step 3 first. The first command here keeps the service of the package from starting, because each site has one of its own:

```sh
sudo systemctl mask php8.4-fpm.service
sudo apt install php8.4-fpm php8.4-cli php8.4-mbstring php8.4-xml php8.4-bcmath php8.4-curl php8.4-intl php8.4-zip php8.4-gd php8.4-redis php8.4-mysql php8.4-sqlite3
```

Then go on with step 2. Steps 4 and 5 are still needed for a few packages that all versions share, such as `php-common`.
