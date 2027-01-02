# Firewall

The firewall lets in only what the server needs. For websites you do not have to change anything.

**State** on the page **Firewall** says whether it is on. If it says that it lets in only what is below, no rule for this server opens anything else. Otherwise it names what to look at.

## Ports that are open

| Port | For |
|---|---|
| 22/tcp, or the one that you have given to SSH | SSH and SFTP |
| 80/tcp and 443/tcp | websites, and the panel at 443 |
| 443/udp | websites with HTTP/3 |
| 3306/tcp for MariaDB, and a port for the PostgreSQL of each site, only while a database there has [direct access](databases.md#direct-access), and only for its addresses | MariaDB, PostgreSQL |

They are under **Ports of the server** and cannot be closed there, but you can choose [who reaches SSH](#who-reaches-ssh). The row of the databases names the sites whose tab **Databases** opens and closes that port. If one of them is not **Open**, the line below it says what to do, or leads to where the reason is.

## Opening a port

You only need this for a program of your own that others are to reach directly. A program behind a [reverse proxy](sites.md#a-reverse-proxy) needs no port, and neither does a database that you [reach over SSH](databases.md#using-a-database-program-on-your-computer). For [direct access](databases.md#direct-access) to a database, the panel opens port 3306 by itself, only for the addresses of that access, so it is refused here.

1. Choose **Open a port** on the page **Firewall**, and enter the port and the protocol. Most programs use TCP.
2. Say under **Who can reach it** who is to connect: **Only these addresses**, one or more, for example `192.0.2.7` or `198.51.100.0/24`, or **Everybody on the internet**. Your own address is there as a proposal.
3. Write under **Note (optional)** what the port is for.
4. Choose **Continue**, and confirm it with a code.

The list then says beside each port who gets in and what listens there. **Open** in green is as you wanted it. In orange, something is different, for example because the rule is missing on the server, or because a rule under **Other rules** lets in others or shuts out all of an entry. A rule that only shuts out a part, such as one attacker, changes nothing here. In red, everybody gets in, because the firewall is off or lets in whatever no rule is about.

Open ports are found within minutes. If everybody can connect, the program behind it has to keep strangers out by itself.

**Change** beside the port lets in others, more or fewer. It takes a code if somebody gets in who does not now, or if the server lacks something of the list, which every change opens again. Nobody is out in between who gets in before and afterwards. **Delete this port** is there as well, and closes it. Whoever is connected already can go on until that connection ends.

To open a port only for your VPN, enter the network of the VPN under **Only these addresses**, for example `10.8.0.0/24`. The port of the VPN itself is one of your ports as well. If it is your only way to the server, do not close it: you would lock yourself out.

## Who reaches SSH

Everybody on the internet reaches SSH at first, and strangers try passwords there. If you always come from the same addresses, let in only those:

1. Choose **Change** beside the port of SSH, under **Ports of the server**.
2. Choose **Only these addresses**. Your present address is there already. Add the other ones from which you, your people or programs use SSH or SFTP.
3. Choose **Continue**, and read the question. It says if your own address is not in the list, and which sites have SSH keys: whoever uses one from another address does not get in any more. Services such as GitHub Actions come from addresses that change all the time, so they need **Everybody on the internet**.

A list with only IPv4 addresses lets nobody in over IPv6: whoever connects by a name that also has an IPv6 address may wait a moment until the program tries IPv4.

The list counts at each port of SSH, also if you [give it another one](ssh.md#another-port-for-ssh). Whoever is logged in stays until that connection ends.

**If your address changes,** the panel is still there: open the page **Firewall** and change the list. If only some addresses can reach the panel as well, use the console of your provider, and see [Lost access](access.md#lost-access).

## If a port cannot be reached

- **Nothing listens on it.** The page **Firewall** says so beside the port. Start the program first. It has to listen at the address of the server, and not only at `127.0.0.1`.
- **Your provider has a firewall as well.** Open the port there, too.
- **A rule of somebody else keeps it closed.** It is under **Other rules**, and **Remove these rules** takes it away.
- **Your address is blocked.** After wrong passwords for SSH, your address cannot reach SSH for an hour. See [Lost access](access.md#lost-access).

If the page says that the server does not have all of your ports, that a change is only half done, or that the last one has failed, choose **Apply the rules again**.

## Rules made with `ufw`

The panel uses `ufw`, and its rules belong to the panel. Make yours on the page **Firewall**, and not with the command `ufw`:

- **You add a rule with `ufw`.** It counts at once, but is under **Other rules**. It goes with the next change on the page, and the question before that names it. If you need what it opens, open that port in the panel first.
- **You delete a rule of the panel with `ufw`.** It comes back within six hours. Use **Delete this port** on the page.
- **You run `sudo simple-panel setup` again.** It takes away everything that is not from the panel, and names each rule.

**Remove these rules** takes away everything under **Other rules** at once. If one of them keeps somebody out, the panel asks for a code, because he gets in afterwards.

The panel only opens ports. It has no rules that keep out single addresses. After wrong passwords for SSH, the server does that by itself.

The panel does not touch these, and does not show them:

- rules for traffic that the server only passes on (`ufw route`), and for connections that it makes itself (`ufw allow out`),
- what somebody has written into other files of `ufw` by hand, such as `/etc/ufw/before.rules`, or into nftables,
- ports of containers and virtual machines, such as those of Docker, Podman or libvirt, which usually go past these rules.

If a port of Docker is open that the panel notices, **State** names it. To keep others out, publish the port only for this server, for example `127.0.0.1:8080:80` in place of `8080:80`, and use a [reverse proxy](sites.md#a-reverse-proxy).

Do not use another firewall next to `ufw`, such as firewalld or a file of nftables: they remove the rules of each other. The panel has a table of its own in nftables, `simple_panel`. It is about what the sites on this server reach, and not about who reaches the server. It refuses something only to [sites](sites.md#what-a-site-reaches), and changes nothing for other programs, and no other rule depends on it. If something removes it, the panel puts it back.

## If the firewall is off

This turns it on, with the rules of the panel:

```sh
sudo simple-panel setup
```

To turn it off yourself, run `sudo ufw disable`. Every port of the server can be reached then. If you only stop it with `systemctl`, it comes back within six hours.
