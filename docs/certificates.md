# Certificates

With a certificate, browsers open a site over `https` without a warning. The panel gets one from Let's Encrypt for every new site, and renews it by itself.

## Getting a certificate

Point the DNS of all names of the site to the server, and wait. The panel looks every 15 minutes whether they lead there, and then orders the certificate. **Check and order now** on the tab **Certificate** does that at once.

Until then, the site has a certificate that the server has made itself, about which browsers warn. It works over `http` meanwhile. Once a trusted certificate covers every name of the site, visitors who use `http` are sent to `https`.

## What the tab says

- **Valid:** the certificate covers all names of the site, and the panel knows of nothing that is in the way of its renewal.
- **Self-signed:** the server has made it itself, so browsers warn. The one from Let's Encrypt has not come yet, or you have chosen it like that.
- **Incomplete:** a name of the site is not in the certificate, so browsers warn about that name.
- **Not renewed yet** and **Renewal not certain:** the site works, but the next certificate has not come in time, or something is in the way of it. **Check and order now** looks at it again and says what it is.
- **Expires soon,** with 14 days left or less, and **Expired:** a certificate of your own has to be uploaded again. One from Let's Encrypt should have been renewed long before, so look at what the tab says below **Let's Encrypt**.
- **Another certificate:** somebody has changed the nginx file of the site by hand. The panel looks after that certificate no more.

## If no certificate comes

As long as a name is missing, the tab **Certificate** lists each one, with what is in the way and what to do about it. These are the usual reasons:

- **A name has no DNS record.** Create an A record with the address of the server, where the DNS of the domain is managed. The `www` name is forgotten easily.
- **A name leads to another server.** Correct its A record, and also its AAAA record for IPv6, if it has one.
- **Port 80 is closed,** in a firewall of your provider. Let's Encrypt needs it.
- **You do not need the name.** Take it out of **Other names (optional)** on the tab **Settings**.

After a failed order, the panel waits longer before it tries again. The tab says until when.

## Another certificate

Choose **Change** beside **The site uses**, and then one of these:

- **Let's Encrypt:** free and trusted by all browsers. New sites have it.
- **Your own certificate:** one that you have from somewhere else. Choose **Upload** beside **Upload your own certificate**, and paste it together with its intermediate certificates and its private key, and then choose **Upload and use**. Nobody renews it but you, and the panel warns 14 days before it expires.
- **Self-signed:** encrypted as well, but browsers warn about it. It is for tests.

The panel orders no wildcard certificates, such as one for `*.example.com`. Upload one of your own if you need it.

## The kind of key

The certificates that the panel orders or makes have a key on the elliptic curve P-384, which Let's Encrypt recommends. Those from before version 0.1.3 have one on P-256, and get the new kind when they are renewed, without anything for you to do. If you have chosen a curve for a certificate with certbot yourself, it stays.

## The certificate of the panel

It comes in the same way, if the panel has a domain. See [Another domain or e-mail address](access.md#another-domain-or-e-mail-address).
