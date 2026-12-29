# Certificates

With a certificate, browsers open a site over `https` without a warning. The panel gets one from Let's Encrypt for every new site, and renews it by itself.

## Getting a certificate

Point the DNS of all names of the site to the server, and wait. The panel looks every 15 minutes whether they lead there, and then orders the certificate. **Check and order now** on the tab **Certificate** does that at once.

Until then, the site has a certificate that the server has made itself, about which browsers warn. It works over `http` meanwhile. Once a trusted certificate covers every name of the site, visitors who use `http` are sent to `https`.

## What the tab says

If several things are so at once, all of them stand there, the worst first. The overview of the site says the same.

- **Valid:** the certificate covers all names of the site, and the panel knows of nothing that is in the way of its renewal.
- **Self-signed:** the server has made it itself, so browsers warn. The one from Let's Encrypt has not come yet, or you have chosen it like that.
- **Incomplete:** some names of the site are not in the certificate, so browsers warn there. The tab says which.
- **Browsers warn:** this is about a certificate that you have uploaded, and the reason stands beside it, for example that the certificate of its issuer is missing.
- **Order failed** and **Not possible for each name:** what is in the way stands below **Let's Encrypt**.
- **Expires soon,** with less than 14 days left, and **Expired:** upload a certificate of your own again. One from Let's Encrypt should have been renewed long before.
- **Not renewed yet:** a certificate from Let's Encrypt is renewed about 30 days before its end, and this one was not. The panel orders a new one itself about 22 days before the end, and then the tab says if that fails. If you do not want to wait, look for the reason on the server: `sudo tail -n 50 /var/log/letsencrypt/letsencrypt.log`.
- **Missing:** the certificate is not there or cannot be read. **Apply the settings again** on the overview, if it is there, repairs that.
- **Not valid yet:** the certificate counts from a later time on, or the clock of the server is wrong.
- **Another certificate:** somebody has changed the nginx file of the site by hand. The panel does not look after that certificate.
- **Not known:** the server does not answer, or does not have the site.

## If no certificate comes

As long as a name is missing, the tab **Certificate** lists each one, with what is in the way and what to do about it. These are the usual reasons:

- **A name has no DNS record.** Create an A record with the address of the server, where the DNS of the domain is managed. The `www` name is forgotten easily.
- **A name leads to another server.** Correct its A record, and also its AAAA record for IPv6, if it has one.
- **Port 80 is closed,** in a firewall of your provider. Let's Encrypt needs it.
- **You do not need the name.** Take it out of **Other names (optional)** on the tab **Settings**.

After a failed order, the panel waits longer before it tries again by itself. The tab says until when. Saving other settings of the site does not order either. If the site gets other names, the panel orders at once.

Let's Encrypt has limits of its own. Two of them are met now and then: five failed checks of the same name within an hour, and five certificates for exactly the same names within a week. The panel does not count that. **Check and order now** asks Let's Encrypt each time, and if it refuses, you read its answer, with the time from which it goes on if it names one. Until then, the panel orders nothing by itself for the same names.

## Another certificate

Choose **Change** beside **Chosen**, and then one of these:

- **Let's Encrypt:** free and trusted by all browsers. New sites have it.
- **Your own certificate:** one that you have from somewhere else. Choose **Upload** beside **Upload your own certificate**, paste it together with its intermediate certificates and its private key, enter a code, and choose **Upload and use**. Nobody renews it but you, and the panel warns 14 days before it expires.
- **Self-signed:** encrypted as well, but browsers warn about it. It is for tests.

The panel orders no wildcard certificates, such as one for `*.example.com`. Upload one of your own if you need it.

## The kind of key

The certificates that the panel orders or makes have a key on the elliptic curve P-384, which Let's Encrypt recommends. Those from before version 0.1.3 have one on P-256, and get the new kind when they are renewed, without anything for you to do. If you have chosen a curve for a certificate with certbot yourself, it stays.

## The certificate of the panel

It comes in the same way, if the panel has a domain. See [Another domain or e-mail address](access.md#another-domain-or-e-mail-address).
