# Firewall

The firewall lets in only what the server needs. For websites you do not have to change anything.

**State** on the page **Firewall** says whether it is on. If it says that it lets in only what is below, no rule for this server opens anything else. Otherwise it names what to look at.

## Ports that are open

| Port | For |
|---|---|
| 22/tcp, or the one that you have given to SSH | SSH and SFTP |
| 80/tcp and 443/tcp | websites, and the panel at 443 |
| 443/udp | websites with HTTP/3 |

They are under **Ports of the server**, and the panel cannot close them. If one of them is not **Open**, the line below it says why, and what to do.

## Opening a port

You only need this for a program of your own that others are to reach directly. A program behind a [reverse proxy](sites.md#a-reverse-proxy) needs no port, and neither does a database that you [reach over SSH](databases.md#using-a-database-program-on-your-computer).

1. Choose **Open a port** on the page **Firewall**, and enter the port and the protocol. Most programs use TCP.
2. Enter an address or a range under **Only for (optional)** if not everybody is to connect, for example `192.0.2.7`. If this is empty, everybody on the internet can.
3. Write under **Note (optional)** what the port is for.
4. Choose **Continue**, and confirm it with a code.

The list then says beside each port who gets in and what listens there. **Open** in green is as you wanted it. In orange, something is different, for example because the rule is missing on the server. In red, everybody gets in, because the firewall is off or lets in whatever no rule is about.

Open ports are found within minutes. If everybody can connect, the program behind it has to keep strangers out by itself.

**Delete** beside the port closes it again. Before that, the panel says what listens there and who still gets in because of another rule of your list. Whoever is connected already can go on until that connection ends.

To open a port only for your VPN, enter the network of the VPN under **Only for (optional)**, for example `10.8.0.0/24`. The port of the VPN itself is one of your ports as well. If it is your only way to the server, do not close it: you would lock yourself out.

## If a port cannot be reached

- **Nothing listens on it.** The page **Firewall** says so beside the port. Start the program first. It has to listen at the address of the server, and not only at `127.0.0.1`.
- **Your provider has a firewall as well.** Open the port there, too.
- **A rule of somebody else keeps it closed.** It is under **Other rules**, and **Remove these rules** takes it away.
- **Your address is blocked.** After wrong passwords for SSH, your address cannot reach SSH for an hour. See [Lost access](access.md#lost-access).

If the page says that the server does not have all of your ports, that a change is only half done, or that the last one has failed, choose **Apply the rules again**.

## Rules made with `ufw`

The panel uses `ufw`, and its rules belong to the panel. Make yours on the page **Firewall**, and not with the command `ufw`:

- **You add a rule with `ufw`.** It counts at once, but is under **Other rules**. It goes with the next change on the page, and the question before that names it. If you need what it opens, open that port in the panel first.
- **You delete a rule of the panel with `ufw`.** It comes back within six hours. Use **Delete** on the page.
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
