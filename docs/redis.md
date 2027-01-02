# Redis

Redis keeps data in the memory of the server, which is faster than files or a database. A site with PHP can have its cache, its queue and its sessions there. No site needs it: one without Redis works as before, and a server on which no site has it has nothing of it installed.

Each Redis belongs to one site. No other site reaches it, and nobody from outside, because it listens on no port.

## Adding Redis

1. Open the site and go to **Redis**.
2. Enter the memory under **Add Redis** and choose what happens **When it is full**. For a cache, both are right as they are proposed. Choose **Add**. The first Redis on a server also installs the program, which takes a minute or two.
3. Go back to the tab. Under **Use it in the site**, unfold the line with your application. There are the lines for its settings, with a button that copies them. There may be a warning above them. Read it first.

What these lines do is on the pages about [Laravel](laravel.md#a-cache-a-queue-and-sessions-in-redis) and [WordPress](wordpress.md#a-faster-site-with-redis). Any other program needs only the socket, which is there as well: it takes the place of the host, the port is 0, and there is no password.

## One or two

The choice under **When it is full** decides what a Redis is good for:

| | **Remove what was used least recently** | **Refuse new data** |
|---|---|---|
| For | a cache | a queue and sessions |
| When it is full | old entries make room for new ones | it takes nothing new, and pages that put a job into a queue or use a session show an error |
| If the server crashes | what came within the last minutes can be lost | at most the last second is lost |

One Redis cannot do both. If a site has its cache and its queue in the same one, either jobs and sessions disappear when the memory is full, or a large cache keeps new jobs out. So a site that wants both has two, which are called main and second. WordPress needs only one, for its cache.

You can change the memory and this choice at any time: unfold the settings of the Redis, and choose **Save**. The data stays. With less memory, one for a cache removes what does not fit any more. One that refuses new data does not take less than it has in use, and before it becomes one that removes data, the panel asks whether you mean it, and for a code, because jobs and sessions can be lost. With less memory, what does not fit any more goes at once, and the question says so. The tab says how much it has in use.

## How much memory

The proposed 256 MB are a good start for a cache. Redis takes only what its data needs. You can give each one at most half of the memory of the server. Redis, PHP, the cron jobs, the programs and the PostgreSQL of a site together can have 75 % of it, see [Limits of a site](php.md#limits-of-a-site).

A cache that is full is nothing bad: the tab then says how many entries were removed. If that number grows quickly, more memory makes the site faster. For one that refuses new data, the panel warns from 85 % on, on the tab with the words "Almost full", on the overview of the site and on the dashboard. Then give it more memory, or find out why so many jobs wait.

## What the states mean

- **"Running":** all is well, also if a cache is full and removes old entries.
- **"Almost full":** see [How much memory](#how-much-memory).
- **"Takes no new data":** it is full, or cannot write to the disk. Pages that put a job into a queue or use a session show an error until that is solved. The top of the tab says what to do.
- **"Not in order":** it runs, but the last copy of its data to the disk has failed, see [If something does not work](#if-something-does-not-work).
- **"Other settings":** it runs, but not with the settings that the panel lists, or the site has changed them itself. The line says how it is on the server.
- **"Being changed", "Being removed" or "Not known":** a job is still at it, or the site was put back and its settings are not there yet. The page shows once that has ended.
- **"Starting":** it is reading its data, which takes longer if there is much of it.
- **"Runs, but gives no answer":** it is there, but the panel cannot tell how it is. A long script of the site can be the reason. Load the page again in a moment.
- **"Does not run", "Not set up" or "Not on the server":** what the site keeps in it is missing. The top of the tab says what to do.
- **"Not removed":** you have removed it, but that has not worked, so it is still there with its data. The next change on the tab tries that again.

A Redis under **Only on the server** goes on running, but the panel does not know it, for example because the panel was installed again. **Take over** brings it into the list with its data.

## Updates

Redis comes from [packages.redis.io](https://packages.redis.io), and is updated by itself like everything else, see [Updates](server.md#updates). Each Redis is restarted for that, one after the other. The site does not reach it for about a second, or for longer if it has much data to read, and then it has all of it again.

## Backups and restores

**No backup has the data of a Redis,** only its settings. A cache fills itself again, but jobs that wait and sessions cannot be had back. If jobs that wait have to outlast the loss of the server, keep the queue in the database, which is in every backup: `QUEUE_CONNECTION=database` with Laravel. They then come back as they were at that moment, so jobs that were done after the backup run again, and may send a mail a second time.

- **A restore of the databases of a site empties its Redis.** Jobs and sessions that are newer than the databases would not go together with them.
- **A restore of only the files leaves it as it is.**
- **A site that was deleted comes back with an empty Redis,** also on another server.

## Removing it

Take the lines out of the settings of the site first, or it shows errors. The pages about [Laravel](laravel.md#without-redis-again) and [WordPress](wordpress.md#a-faster-site-with-redis) say how. [Programs](programs.md) that use it, such as Horizon, have to stop using it as well. Then choose **Remove** on the tab, and confirm it with a code. All data in it is deleted for good.

A site that is turned off keeps its Redis. A site with Redis cannot become one without PHP before you have removed it.

## Looking into it

Log in to the site [over SSH](ssh.md) and use `redis-cli` with the socket, which is on the tab under **Use it in the site**, or in the row of one that only the server has. This shows how it is, and the second command deletes everything in it, for example an old cache:

```sh
redis-cli -s SOCKET INFO
redis-cli -s SOCKET FLUSHALL
```

What a site sets there with `CONFIG SET` counts until Redis starts again. The tab says so, and **Save** brings your settings back at once.

## A Redis of your own

The package of Redis comes with a service of its own, `redis-server`, which listens on `127.0.0.1:6379`, where every site could reach it. So the panel keeps it masked, and masks and stops it again if somebody starts it. If you need a Redis for something that is not a site, make a service with another name for it, give it a user of its own, and let it use a socket that only this user can open, or a password.

## If something does not work

- **The job says that Redis is on the server already:** somebody has installed it without the panel, which does not touch it. As long as it is there, no site can have one from the panel. If nobody needs it, remove it from the server and choose **Apply it again** on the tab. If it has to stay, choose **Remove** on the tab, or the panel goes on saying that the Redis of the site is missing.
- **The job says that its package repository cannot be used:** the server does not reach packages.redis.io. Nothing was installed. Wait, and choose **Apply it again** on the tab.
- **"Connection refused" or "No such file or directory" in the log of the site:** Redis does not run, or the socket in the settings is another one than on the tab. The tab says whether it runs, and names the command that shows why not.
- **"OOM command not allowed when used memory > 'maxmemory'":** a Redis that refuses new data is full. Give it more memory.
- **"called without any password configured":** the settings of the site have a password for Redis from before. Take it out: this one has none.
- **The tab says that the Redis on the server is not as it is listed:** a change has failed, or somebody has restored an older backup on the server. Nothing changes by itself. **Apply it again** gives it the settings of the panel, and the question before that says what it changes. If jobs and sessions can be lost by it, that takes a code. Or save others.
- **The tab says that the last copy to the disk has failed:** make room if the disk is full. Otherwise run `sudo simple-panel setup`, which also [sets what Redis needs for that](server.md#what-the-setup-sets).
