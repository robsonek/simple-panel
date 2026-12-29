# Security

## Reporting a vulnerability

Report it in private, and not in a public issue: open the tab **Security** of this repository and choose **Report a vulnerability**, or go [straight to the form](https://github.com/robsonek/simple-panel/security/advisories/new). You need an account at GitHub. Only the maintainers of the project can read what you write there.

These things help:

- the version of the panel, which `simple-panel version` says on the server, or the bottom of its pages,
- where an attacker begins: a stranger on the internet, a site that he has taken over, or somebody who can sign in to the panel,
- what he reaches in the end,
- the steps, best on a new server with a site made for this, or a small program that shows it.

If you are not sure whether it is a vulnerability, report it in private as well. Leave out passwords, keys and the data of other people, and try things only on a server that is yours.

## What counts

SimplePanel promises to keep sites away from root, from the panel and from each other, and strangers out of the panel. Whatever breaks that is a vulnerability, for example:

- a site that becomes root, or has root do something other than what is meant for it,
- a site that reads or changes files, databases, Redis, processes or backups of another site, or those of the panel,
- a site with a closed network that reaches what this network should refuse,
- a way into the panel without signing in, or past the code that a destructive action asks for,
- the web process of the panel getting more from the part that runs as root than the operations on its list,
- passwords or keys in logs, messages, or files that others can read,
- a package or an update that is installed without a valid signature of the project that it comes from.

[What protects the server, and what remains](https://robsonek.github.io/simple-panel/docs/security.html) has the details. What stands there under "What remains" is known, for example that sites share the disk and can see each other's names. Everybody who can sign in to the panel is an administrator by design.

A hole in WordPress, a plugin or another program that you run in a site belongs to the authors of that program, and so does one in nginx, PHP or MariaDB. If it only exists because of how the panel sets them up, or if it leads out of the site, report it here.

## Which versions get fixes

Only the newest release. Fixes come as a new release, which servers with the package repository of the project install by themselves. There are no fixes for older versions.

## What you can expect

You get an answer in the report itself, and questions if something is not clear. If it is confirmed, the fix is made first and then published with a new release and a description of the problem. It names you if you want that. Please keep the report private until then.

There is no fixed time for an answer or a fix, and there is no reward.
