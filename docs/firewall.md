# Firewall

The firewall lets in only what the server needs. For websites you do not have to change anything.

**State** on the page **Firewall** says whether it is on. If it says that it lets in only what is below, no other port is open through it. Otherwise it names what to look at.

## Ports that are open

| Port | For |
|---|---|
| 22/tcp, or the one that you have given to SSH | SSH and SFTP |
| 80/tcp and 443/tcp | websites |
| 443/udp | websites with HTTP/3 |
| 8443/tcp | the panel |

They are under **Ports of the server**, and the panel cannot close them. If one of them is not **Open**, the line below it says why, and what to do.

## Opening a port

You only need this for a program of your own that others are to reach directly. A program behind a [reverse proxy](sites.md#a-reverse-proxy) needs no port, and neither does a database that you [reach over SSH](databases.md#using-a-database-program-on-your-computer).

1. Choose **Open a port** on the page **Firewall**, and enter the port and the protocol. Most programs use TCP.
2. Enter an address or a range under **Only for (optional)** if not everybody is to connect, for example `192.0.2.7`. If this is empty, everybody on the internet can.
3. Write under **Note (optional)** what the port is for.
4. Choose **Continue**, and confirm it with a code.

Open ports are found within minutes. If everybody can connect, the program behind it has to keep strangers out by itself.

**Delete** beside the port closes it again. Before that, the panel says who listens there, and whether the port stays open because of another rule. Whoever is connected already can go on until that connection ends.

If you reach the server only through a port that you have opened, for example that of a VPN, do not close it: you would lock yourself out.

## If a port cannot be reached

- **Nothing listens on it.** The page **Firewall** says so beside the port. Start the program first. It has to listen at the address of the server, and not only at `127.0.0.1`.
- **Your provider has a firewall as well.** Open the port there, too.
- **Another rule keeps it closed.** The page names it.
- **Your address is blocked.** After wrong passwords, your address cannot reach the panel, or neither the panel nor SSH, for an hour. See [Lost access](access.md#lost-access).

If the page says that the server does not have all of your ports, or that the last change has failed, choose **Apply the rules again**. It says first what it opens and closes.

## Ports that are not in your list

The panel has opened those under **Not in your list**, but does not know them any more, for example because it was installed again. They stay open until you decide: open the same port again to have it in your list, or choose **Delete** if nobody needs it.

## Rules that the panel has not made

If you have used `ufw` on the server, these rules are under **Other rules**. The panel leaves them alone. Each one that lets somebody in is there with who gets in. Do not use another firewall next to it, such as firewalld or a file of nftables: they remove the rules of each other.

Docker opens the ports that its containers publish by itself, usually past this firewall: also those that no rule here opens. If the panel sees one, **State** names it. To keep others out, publish the port only for this server, for example `127.0.0.1:8080:80` in place of `8080:80`, and use a [reverse proxy](sites.md#a-reverse-proxy).

The panel has a table of its own in nftables, `simple_panel`. It is about what the sites on this server reach, and not about who reaches the server. It refuses something only to sites whose [network is closed](sites.md#what-a-site-reaches), and notes what the others reach. It changes nothing for other programs, and no other rule depends on it. If something removes it, the panel puts it back.

If the page says that the firewall is off, this turns it on:

```sh
sudo simple-panel setup
```
