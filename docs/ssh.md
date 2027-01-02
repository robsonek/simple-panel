# SSH and SFTP

With SSH you run commands in a site, and with SFTP you copy its files. Both need a key, and never a password.

## Letting somebody in

1. If the person has no key yet, this makes a pair on his computer:

   ```sh
   ssh-keygen -t ed25519
   ```

2. Open the site and go to **SSH**. Unfold **Add a key** if it is folded, and paste the content of `~/.ssh/id_ed25519.pub`, which is one line. The file without `.pub` is the private key and never leaves the computer.
3. Enter a name, so that you know later whose key it is. Choose **Continue**, and confirm it with a code.

In the question before the code, an apostrophe and some other signs of the name are shown as a dot, such as "Anna·s laptop", so that no name can look like words of the panel. The name itself stays as you have entered it.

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
- It cannot choose a port to listen on. The only tunnels are those to its databases: to `127.0.0.1`, port 3306 for MariaDB and 5432 for PostgreSQL, see [Using a database program on your computer](databases.md#using-a-database-program-on-your-computer).

## Taking access away

Choose **Delete** beside the key. All open sessions of the site end, whoever has opened them.

A site that is disabled still lets its keys in. Delete them if that is not what you want.

Keys with the label **Only on the server** let somebody in as well, but the panel does not know them. This happens if the panel was installed again, if a deletion did not finish, or if somebody has added a key on the server. The panel leaves them alone until you delete them here. Delete those that nobody needs.

A key with the label **Not on the server** lets nobody in at present, for example because somebody has removed it there. Sessions that were opened with it go on, and the next change of the keys brings it back: the question before it says so. If nobody is to get in with it, delete it here as well, which ends the sessions.

## Two kinds of logins

- **A site:** its user name begins with `sp_`. Its keys are on the tab **SSH** of the site. It cannot use `sudo`.
- **The administrator of the server:** the user with whom you have started the setup. All commands with `sudo simple-panel` need this one. The panel does not manage its keys, see [The keys of the administrator](access.md#the-keys-of-the-administrator).

Copy files into a site with the login of the site. If the administrator has copied them, they belong to the wrong user, and the site cannot change them.

## Another port for SSH

1. Write the port into a file of your own on the server:

   ```sh
   echo 'Port 2222' | sudo tee /etc/ssh/sshd_config.d/10-port.conf
   ```

2. Run `sudo simple-panel setup`, before SSH reads this file. It opens the new port in the firewall, for the same people as the one before. It ends with an error, because SSH does not use the port yet.
3. Run `sudo sshd -t && sudo systemctl reload ssh`. Keep your session open, and log in with another one: `ssh -p 2222` and the address as before.
4. Run `sudo simple-panel setup` again. It closes the port from before.

If you reload SSH first, the firewall does not let you in at the new port. Your open session goes on: run the setup in it.

If SSH still uses the port from before as well, there is a line `Port` in another file. `sudo grep -ri '^port' /etc/ssh` finds it.

## If you cannot connect

- **"Permission denied (publickey)":** the key is not on the tab, or your program uses another one. `ssh -i ~/.ssh/id_ed25519` followed by the address names it. Look at the user name as well.
- **"Connection refused", or no answer:** after five failed logins within ten minutes, SSH lets nobody in from your address for an hour. [Lost access](access.md#lost-access) says how to end that at once.
- **The tab shows a warning:** it says what is wrong. **Apply the SSH keys again** repairs what was changed on the server, and says first what that does. It takes a code if it lets in a key that the server does not have now.
- **Nobody gets into any site since an update of the panel:** see below.

### Nobody gets into any site

"The SSH server may not have read its configuration for sites" on the tab **SSH** means that the panel is not certain whether the SSH server keeps the sites apart. Until it is, it lets nobody into a site, and the open sessions of sites end. The websites go on, and so does your own access as the administrator. The dashboard says "Nobody can log in to" and the site for as long as that is so.

The panel has the SSH server read its files once more by itself, but not if that could let in more people or lock you out, or if the configuration of the SSH server does not work. The tab then says what is in the way:

- **A file of the SSH server was changed, and it has not read it yet.** Mostly it is this one. Before the update, the dashboard says "Somebody has changed the files of the SSH server, and it has not read them since": if you settle that first, the sites stay open.
- **Its configuration does not work.** `sudo sshd -t` names the line. Correct it.
- **It listens at another port than its configuration says.** Do not reload SSH before the first step below: the firewall may not let you in at the new port yet.
- **It has a line `Include` that Debian does not have, or a link in the place of a file or directory.** Put the content into files in `/etc/ssh/sshd_config.d` and delete the line, or put a real file or directory there. The two steps below alone are often not enough then.
- **There is a user of yours whose name begins with `sp_`,** as those of sites do. Give him another name when you can. The two steps below let the sites in again also without that.

Then have it read its files:

1. Run `sudo simple-panel setup`. It says whether you still get in with what somebody has changed, and whether SSH then accepts passwords or root.
2. If it has nothing against it, and you want what it says, run `sudo sshd -t && sudo systemctl reload ssh`. Keep your session open until you have logged in with another one.

Within five minutes, the sites are open again.
