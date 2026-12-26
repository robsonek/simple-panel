# PHP

Several versions of PHP can be installed next to each other, and each site uses one of them.

## Changing the version of a site

1. Open the page **PHP**. If the version is under **Available**, choose **Install** beside it. It begins without the extensions that you have added to another version, so add them now, see [Extensions](#extensions).
2. Open the site and go to **Settings**. Choose the version under **PHP version**, and then **Save and apply**.
3. Look at the site. If it does not work, choose the previous version again.

The page **PHP** says until when each version gets security fixes. Take the newest one that your application supports. The panel warns about a site whose version gets none any more.

Cron jobs, programs and SSH sessions use the version of the site, too.

**Remove** takes a version off the server, if no site uses it. **Repair** is there if packages of a version are missing or half installed.

## Limits of a site

The tab **PHP** of a site has these limits:

| Limit | New site | Possible | What it means |
|---|---|---|---|
| **Memory limit (MB)** | 256 | 64 to 4096 | The most memory that one request may use. |
| **Largest upload (MB)** | 64 | 1 to 2048 | The largest file that a visitor can upload. |
| **Execution time (seconds)** | 60 | 10 to 3600 | How long a script may run before PHP stops it. |
| **Input variables** | 3000 | 1000 to 100000 | The most form fields that PHP reads from one request. |
| **Processes** | 5 | 1 to 200 | How many requests PHP handles at the same time, while others wait. |

- **"Allowed memory size exhausted" in the log:** raise **Memory limit (MB)**.
- **The site is slow when many people are there:** raise **Processes**. PHP, the cron jobs, the [programs](programs.md) and the [Redis](redis.md) of a site together can have 75% of the memory of the server, and the panel warns if the processes of PHP alone can be more than that.

After a change of the limits, requests that PHP is answering have up to 10 seconds to end, and new ones wait for that long. What takes longer is cut off, so change limits at a quiet time.

## Extensions

Each version has what WordPress and Laravel need. The page **PHP** lists some more under **Extensions**, and says what each of them is for. Choose one beside the version, and then **Add**. All sites with this version get it, also in their cron jobs, programs and SSH sessions, and their PHP is restarted for that.

Think twice about imagick if a site accepts uploads: it reads hundreds of formats, and security holes are found in it again and again.

Others can only be installed on the server. This is for YAML and PHP 8.5:

```sh
sudo apt install php8.5-yaml
```

Then restart the PHP of the sites that need it, on the page **Server** under **Services**. Such an extension is updated together with PHP.

## If PHP cannot be updated

PHP comes from [packages.sury.org](https://packages.sury.org/php/). If that cannot be reached, the page **Server** says so, and what is installed goes on working. Wait for some days first. If it ever stops for good, see [PHP without Sury](php-without-sury.md).
