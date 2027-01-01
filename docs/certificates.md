# Certificates

With a certificate, browsers open a site over `https` without a warning. The panel gets one from Let's Encrypt for every new site, and renews it by itself. If one ends soon nevertheless, the panel warns you, on the **Dashboard** and [by mail](notifications.md): Let's Encrypt writes to nobody.

## Getting a certificate

Point the DNS of all names of the site to the server, and wait. The panel looks every 15 minutes whether they lead there, and then orders the certificate. **Check and order now** on the tab **Certificate** does that at once.

Until then, the site has a certificate that the server has made itself, about which browsers warn. It works over `http` meanwhile. Once there is a trusted certificate, visitors who use `http` are sent to `https`, at the names that are in it.

A name that does not lead to the server does not keep the others waiting: they get a certificate without it, also if it is the first name of the site. Once it does lead there, it gets into the certificate by itself, within about 15 minutes.

## What the tab says

If several things are so at once, all of them stand there, the worst first. The overview of the site says the same.

- **Valid:** the certificate covers all names of the site, and the panel knows of nothing that is in the way of its renewal.
- **Self-signed:** the server has made it itself, so browsers warn. The one from Let's Encrypt has not come yet, or you have chosen it like that.
- **Incomplete:** some names of the site are not in the certificate, so browsers warn there. The tab says which.
- **Browsers warn:** this is about a certificate that you have uploaded, and the reason stands beside it, for example that the certificate of its issuer is missing.
- **Visitors see an error:** a name is proxied at Cloudflare, which has no certificate for it. See [If Cloudflare has no certificate](#if-cloudflare-has-no-certificate).
- **Order failed** and **Not possible for some names:** what is in the way stands below **Let's Encrypt**.
- **Expires soon,** with less than 14 days left, and **Expired:** upload a certificate of your own again. One from Let's Encrypt should have been renewed long before.
- **Not renewed yet:** a certificate from Let's Encrypt is renewed about 30 days before its end, and this one was not. The panel orders a new one itself about 22 days before the end, and then the tab says if that fails. If you do not want to wait, look for the reason on the server: `sudo tail -n 50 /var/log/letsencrypt/letsencrypt.log`.
- **Missing:** the certificate is not there or cannot be read. **Apply the settings again** on the overview, if it is there, repairs that.
- **Not valid yet:** the certificate counts from a later time on, or the clock of the server is wrong.
- **Not known:** the server does not answer, or does not have the site.

## If no certificate comes

As long as a name is missing, the tab **Certificate** lists each one, with what is in the way and what to do about it. These are the usual reasons:

- **A name has no DNS record.** Create an A record with the address of the server, where the DNS of the domain is managed. The `www` name is forgotten easily.
- **A name leads to another server.** Correct its A record, and also its AAAA record for IPv6, if it has one.
- **Port 80 is closed,** in a firewall of your provider. Let's Encrypt needs it.
- **You do not need the name.** Take it out of **Other names (optional)** on the tab **Settings**.

A name that is in the certificate stays in it if the DNS fails for a moment or Let's Encrypt refuses the name. When the panel has to order the next certificate, for another name or for a renewal, it only leaves the name out if two checks in a row find that it leads elsewhere, or if the present certificate is about to end. If you change the names of the site or choose **Check and order now**, one check is enough.

After a failed order, the panel waits longer before it tries again by itself. The tab says until when. Saving other settings of the site does not order either. If the site gets other names, the panel orders at once.

Let's Encrypt has limits of its own. Two of them are met now and then: five failed checks of the same name within an hour, and five certificates for exactly the same names within a week. The panel does not count that. **Check and order now** asks Let's Encrypt each time, and if it refuses, you read its answer, with the time from which it goes on if it names one. Until then, the panel orders nothing by itself for the same names.

## If Cloudflare has no certificate

If a name is proxied at Cloudflare, visitors get the certificate of Cloudflare and not the one of your server. The free one there is only for the domain itself and names with one part before it, such as `shop.example.com`. For `www.shop.example.com` there is none, and browsers show an error about the handshake. No setting on your server helps against that, and neither does "Full (strict)".

Do one of these:

- Use a name with one part less, such as `www-shop.example.com`.
- Turn off the proxy for this name at Cloudflare (DNS only). Visitors then come to your server directly and get its certificate.

If you have only just added the name at Cloudflare, wait a few minutes. While the tab names one, the panel looks again every 15 minutes. If you turn on the proxy later, choose **Check and order now** to have it looked at.

## Another certificate

Choose **Change** beside **Chosen**, and then one of these:

- **Let's Encrypt:** free and trusted by all browsers. New sites have it.
- **Your own certificate:** one that you have from somewhere else. Choose **Upload** beside **Upload your own certificate**, paste it together with its intermediate certificates and its private key, enter a code, and choose **Upload and use**. Nobody renews it but you, and the panel warns 14 days before it expires.
- **Self-signed:** encrypted as well, but browsers warn about it, and visitors who use `http` are not sent to `https`. It is for tests.

To change it takes a code, also if you choose a certificate that you have uploaded before. Only the way from **Self-signed** to Let's Encrypt takes none. Until Let's Encrypt has given a certificate, the site has a self-signed one.

The panel orders no wildcard certificates, such as one for `*.example.com`. Upload one of your own if you need it.

## Only https

With **Browsers open the site only over https (HSTS)** on the tab **Certificate**, a browser that has been to the site goes straight to `https` for the next 30 days, even if somebody types or links `http`. So nobody on the way, such as in a public network, can lead it elsewhere. It is off until you turn it on.

Nobody can take that back for the browsers, not even by turning it off. Without a valid certificate, they then open the site neither over `https` nor over `http`, and let nobody past the warning. So leave it off if the site is to move to a server without `https`, and renew a certificate of your own in time.

It counts for the names of this site, at every port. A program of your own without `https` at one of these names, such as `http://example.com:8080`, needs another name, or you open it at the address of the server.

The site only tells browsers while visitors who use `http` are sent to `https`. If that ends, for example because the certificate has expired, the tab says so. Browsers that know it already stay with `https`.

To turn it off takes a code. Choosing **Self-signed** ends it as well.

If your application sends the header `Strict-Transport-Security` itself, its own counts for its pages. Then leave this off, or images and other files tell the browsers something else than the pages. Also leave it off if you have set the header in a [file of your own](own-settings.md#directives-for-nginx): both would be sent, and only the one of the panel counts.

## The kind of key

The certificates that the panel orders or makes have a key on the elliptic curve P-384, which Let's Encrypt recommends. If you have chosen a curve for a certificate with certbot yourself, it stays.

## The certificate of the panel

It comes in the same way, if the panel has a domain. See [Another domain](access.md#another-domain).
