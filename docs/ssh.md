# SSH and SFTP

With SSH you run commands in a site, and with SFTP you copy its files. Both need a key, and never a password.

## Letting somebody in

1. If the person has no key yet, this makes a pair on his computer:

   ```sh
   ssh-keygen -t ed25519
   ```

2. Open the site and go to **SSH**. Under **Add a key**, paste the content of `~/.ssh/id_ed25519.pub`, which is one line. The file without `.pub` is the private key and never leaves the computer.
3. Enter a name, so that you know later whose key it is. Choose **Continue**, and confirm it with a code.

Whoever has the key can change all files of this site, read the passwords in them and run programs.

## Connecting

The tab **SSH** has the finished commands under **Connect**. They look like these:

```sh
ssh sp_example_com_0123ab@example.com
sftp sp_example_com_0123ab@example.com
```

You are in the directory of the site then. `scp`, `rsync` and `git` use the same address.

In a program with windows, such as FileZilla or WinSCP, choose the protocol SFTP and not FTP. Enter the server and the user name from the tab, and choose your private key in place of a password.

## What a session can do

- `php` is the version of the site. `git`, `curl` and `rsync` are there as well, but by itself no Node.js.
- `simple-panel site reload` has the PHP of the site begin anew and restarts its [programs](programs.md), as the last step of a [deployment](deployment.md#why-the-reload-comes-last).
- `simple-panel program list` shows the programs of the site. With `stop`, `start` or `restart` and a name, you pause one, start it again or restart it, see [Pausing a program from the site](programs.md#pausing-a-program-from-the-site).
- `simple-panel help` lists all that `simple-panel` can do for a site. The other commands of it are for the administrator.
- It sees the files of its own site and of no other one, and no processes outside of the session.
- Programs that you start end with the connection, also in the background. What has to run by itself belongs on the tab **Cron**, and what has to run all the time on the tab **Programs**.
- It reaches the same as the site, see [What a site reaches](sites.md#what-a-site-reaches). `git`, `curl` and `ssh` get to the internet. In a new site they get "Connection refused" or "Could not connect to server" for this server itself and for a private network, for example for a git server there, until you allow it on the tab **Network**.
- It cannot choose a port to listen on. The only tunnel is the one to MariaDB, see [Using a database program on your computer](databases.md#using-a-database-program-on-your-computer).

## Taking access away

Choose **Delete** beside the key. All open sessions of the site end, whoever has opened them.

A site that is disabled still lets its keys in. Delete them if that is not what you want.

Keys under **Only on the server** let somebody in as well, but the panel does not know them. This happens if the panel was installed again, or if somebody has added a key on the server. Delete those that nobody needs.

## Two kinds of logins

- **A site:** its user name begins with `sp_`. Its keys are on the tab **SSH** of the site. It cannot use `sudo`.
- **The administrator of the server:** the user name is `admin`, unless you have chosen another one in the setup. All commands with `sudo simple-panel` need this one. The panel does not manage its keys, see [The keys of the administrator](access.md#the-keys-of-the-administrator).

Copy files into a site with the login of the site. If the administrator has copied them, they belong to the wrong user, and the site cannot change them.

## If you cannot connect

- **"Permission denied (publickey)":** the key is not on the tab, or your program uses another one. `ssh -i ~/.ssh/id_ed25519` followed by the address names it. Look at the user name as well.
- **"Connection refused", or no answer:** after five failed logins within ten minutes, SSH lets nobody in from your address for an hour, and the panel does not answer it either. [Lost access](access.md#lost-access) says how to end that at once.
- **The tab shows a warning:** it says what is wrong. **Apply the SSH keys again** repairs what was changed on the server.
