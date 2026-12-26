# Redis

Redis keeps data in the memory of the server, which is faster than files or a database. A site with PHP can have its cache, its queue and its sessions there. Each Redis belongs to one site: no other site reaches it, and nobody from outside.

## Adding Redis

1. Open the site and go to **Redis**.
2. Enter the memory under **Add Redis**, choose what happens when it is full, and choose **Add**. The first one on a server also installs Redis, which takes a minute or two.
3. **Use it in the site** then has the lines for the settings of your application, with a button that copies them.

## One or two

- **Remove what was used least recently** is for a cache. When it is full, old entries make room for new ones.
- **Refuse new data** is for a queue and for sessions. It loses nothing that it has, but takes nothing new once it is full. From 85 % on, the panel warns.

A site that wants both has two. You can change the memory and this choice at any time, and the data stays.

## Backups

No backup has the data of a Redis. A restore of the databases of a site empties its Redis, because old jobs and sessions do not go together with other databases. A restore of the files alone leaves it as it is.
