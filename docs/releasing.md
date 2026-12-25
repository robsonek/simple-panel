# Releasing simple-panel

This is for the owner of the project. It explains how to create the signing key, publish a release, and what to do when something goes wrong.

A release is a directory of static files: a signed apt repository and `install.sh`. You build it on your Mac, sign it there and upload it to a web server. Servers install the panel with `curl -fsSL https://DOMAIN/install.sh | sudo bash` and later get new versions by themselves through unattended-upgrades.

The signing key stays on your Mac and on your offline backup. It must never be on the web host, in CI, in this repository or on a server that runs the panel.

The examples use `packages.example.com` for the address and `releases@example.com` for the key. Replace both. What has and has not been tried is listed [at the end](#what-has-been-tried).

## What you need

- GnuPG, shellcheck and Go on your Mac (`brew install gnupg shellcheck go`), and Docker running.
- A web host for static files with HTTPS and a domain of your own. Nothing runs on it. Tell it, or the CDN in front of it, not to cache `dists/stable/InRelease`, `Release` and `Release.gpg` for long.
- A test server: a clean Debian 13 that you can throw away.

In every terminal in which you sign, run this first, so that gpg can ask for the passphrase:

```sh
export GPG_TTY=$(tty)
```

## Creating the key

Create a key that is used for nothing else. gpg asks for a passphrase: choose a long one and keep it in your password manager. The key expires after two years, see [Extending the key](#extending-the-key).

```sh
gpg --quick-generate-key "simple-panel releases <releases@example.com>" ed25519 sign 2y
gpg --list-secret-keys --with-fingerprint "<releases@example.com>"
FPR=$(gpg --list-secret-keys --with-colons "<releases@example.com>" | awk -F: '/^fpr/ {print $10; exit}')
echo "$FPR"
```

Write the fingerprint down: the release scripts accept keys by their 40-digit fingerprint only, never by name or address. Keep the angle brackets around the address: without them gpg also finds keys whose address merely contains it.

## Backing up the key

Do this now, before the first release. Without a backup, a dead disk means you can never update the existing servers again. Use a USB stick that you keep elsewhere, or better two of them. Replace `/Volumes/USB` with yours.

```sh
gpg --armor --export-secret-keys "$FPR" > /Volumes/USB/simple-panel-signing-key.asc
cp ~/.gnupg/openpgp-revocs.d/"$FPR".rev /Volumes/USB/simple-panel-revocation.asc
```

The first file is the key itself, still protected by the passphrase. The second is the revocation certificate that gpg made when it created the key: anybody who has it can declare the key dead, so guard it like the key.

Check that the backup can be read, in a directory that you delete afterwards:

```sh
mkdir -m 700 /tmp/sp-restore
gpg --homedir /tmp/sp-restore --import /Volumes/USB/simple-panel-signing-key.asc
gpg --homedir /tmp/sp-restore --list-secret-keys
gpgconf --homedir /tmp/sp-restore --kill all
rm -rf /tmp/sp-restore
```

On a new Mac, restore with `gpg --import /Volumes/USB/simple-panel-signing-key.asc`.

## Publishing a release

Versions are `1.2.0`, or `1.2.0-rc1` for a pre-release, which sorts before `1.2.0`. Every release needs a higher version than the one before: servers never go down to a lower one.

**Publish pre-releases to a [staging address](#trying-a-release-before-every-server-gets-it) only.** There is one suite, `stable`, and every server installs whatever is in it by itself.

1. Commit everything you want in the release.
2. Build it:

```sh
FPR=$(gpg --list-secret-keys --with-colons "<releases@example.com>" | awk -F: '/^fpr/ {print $10; exit}')
export GPG_TTY=$(tty)
export SP_REPO_URL=https://packages.example.com
export SP_SIGNING_KEY="$FPR"
scripts/release.sh 1.0.0
```

The script builds the commit that is checked out when it starts, in a clone of its own, so you can go on working meanwhile: later edits and commits are not part of the release. It refuses uncommitted changes, a version that is not higher than every published one, and a missing key. It warns when a key expires within a year, and when it finds no repository in `dist/repo/` and starts a new one: after the first release that means you have lost it, so stop and [get it back](#keeping-the-repository). It runs `make check`, builds the packages for amd64 and arm64 into `dist/release/1.0.0/` and adds them to the repository in `dist/repo/`. It also builds the documentation. It replaces `dist/repo/` only when the new one is complete, signed and accepted by apt; the one it replaced stays in `dist/repo.previous/`. It refuses to sign with a key that the servers of the previous release would not accept, and prints the keys servers will trust: check that they are yours. It uploads nothing and creates no tag. While it runs, no other release and no upload can work with the same repository; if a script was killed, the next one says which lock to remove.

`SP_REPO_URL` is built into `install.sh`, and every server keeps using it. Choose the domain for good. The script refuses another address than the one in `dist/repo/install.sh`, so that the address of a test repository, left in the shell, does not send new servers there. If the repository really moves, set `SP_MOVE_REPOSITORY=yes` once and keep the old address working.

3. Upload. Look first at what would be copied, then do it:

```sh
scripts/upload.sh --dry-run USER@HOST:WEBROOT
scripts/upload.sh USER@HOST:WEBROOT
```

`upload.sh` copies with rsync in the order that keeps the repository readable at every moment, and deletes nothing on the server. If it is interrupted, servers see either the previous release or the new one, both complete, and it says which; run it again.

If your host does not take rsync, upload the contents of `dist/repo/` by other means, in the same order, and do not delete the old files in `by-hash/` directories:

1. `pool/`
2. `dists/stable/main/`
3. `dists/stable/InRelease`, `dists/stable/Release` and `dists/stable/Release.gpg`
4. `install.sh` and `simple-panel-archive-keyring.asc`, last: after a [change of the signing key](#changing-the-key) the new installer only accepts the new key

4. Upload the documentation, see [The documentation](#the-documentation).
5. Check the release on the test server, see below.
6. Tag the commit and push the tag, as the script printed:

```sh
git tag -a v1.0.0 -m "simple-panel 1.0.0"
git push origin v1.0.0
```

### The documentation

The files in `docs/` are shown by the panel itself, and by a site for everybody who has no panel yet or whose server is gone. `release.sh` builds this site for the version of the release into `dist/release/1.0.0/docs/`. It belongs next to the repository, and this uploads it. Look first here as well:

```sh
SP_DOCS_DIR=dist/release/1.0.0/docs scripts/upload-docs.sh --dry-run USER@HOST:WEBROOT
SP_DOCS_DIR=dist/release/1.0.0/docs scripts/upload-docs.sh USER@HOST:WEBROOT
```

In `docs/demo/` is a demo of the panel: its real pages with made-up data, as files, so it needs no server and shows the version that it was built from. `make docs` makes it together with the documentation, and nothing in it is written by hand. The made-up data is in `internal/docs/demo`, where a new page of the panel has to be named: a test says so.

The script writes `index.html`, which leads to `docs/`, and makes `docs/` a copy of what was built. **Unlike `upload.sh`, it deletes what is in `docs/` and does not belong there,** so that no page stays that a new version does not have any more. It touches nothing else, so servers can go on reading the repository. Never put anything of your own into `docs/` on the web host. So that a wrong destination loses nothing, the script only goes to a place with the package repository, which has to be uploaded first, and only replaces a `docs/` that is empty or has the file `.simple-panel-docs`. Every documentation that `make docs` has built has this file.

Without rsync, delete `docs/` on the web host, and then upload the contents of `dist/release/1.0.0/docs/`, also the hidden file.

- **To correct a page without a release,** change it on top of the commit of the release, so that it does not describe what is not published yet. Then run `make docs VERSION=1.0.0` and `scripts/upload-docs.sh USER@HOST:WEBROOT`. The panel shows its own copy until the next release.
- **A pre-release** has its documentation at the staging address, together with its packages. The public one is always about the newest release.
- **After the release is withdrawn,** upload the documentation of the one before, from its own directory in `dist/release/`, until the next one is out.
- **The address is part of the program:** `internal/docs.Site`, for pages that nobody has to sign in for. If the site moves, change it there, in `README.md` and in `packaging/simple-panel-backup.service`. A test compares them.

### If GitHub Pages is the web host

The web root is a branch then. Check it out into a directory of its own, give that directory to both scripts in place of `USER@HOST:WEBROOT`, and commit and push the result. The branch needs the empty file `.nojekyll` in its root, so that GitHub changes and leaves out nothing:

```sh
git worktree add ../pages gh-pages
scripts/upload.sh ../pages
SP_DOCS_DIR=dist/release/1.0.0/docs scripts/upload-docs.sh ../pages
git -C ../pages status
```

### Keeping the repository

`dist/repo/` holds all versions published so far. git does not track it, so keep a copy. If it is lost, download it from the web host before the next release:

```sh
rsync -a --exclude=/docs --exclude=/index.html USER@HOST:WEBROOT/ dist/repo/
```

## Checking on a test server

For the first release, or to try a new installation, on a clean Debian 13:

```sh
curl -fsSL https://packages.example.com/install.sh | sudo bash
```

The setup asks for the domain of the panel, an e-mail address and your public SSH key. Then:

```sh
simple-panel version
apt-cache policy simple-panel
sudo unattended-upgrade --dry-run --debug | grep 'Allowed origins'
```

The version must be the new one, its line in `apt-cache policy` must have the priority 500, and the allowed origins must include `origin=simple-panel`.

For later releases, keep a test server with the previous version and make it do at once what servers do by themselves once a day:

```sh
sudo apt-get update
sudo unattended-upgrade --verbose
simple-panel version
```

Then sign in to the panel and open a site. A server normally gets a release within one or two days by itself.

### Trying a release before every server gets it

Servers take what is on the web host, so checking after the upload is late. If that worries you, keep a second address for testing and publish there first. The test server has to be installed from that address.

```sh
SP_REPO_URL=https://staging.example.com SP_REPO_DIR="$PWD/dist/repo-staging" scripts/release.sh 1.1.0
SP_REPO_DIR="$PWD/dist/repo-staging" scripts/upload.sh USER@STAGING:WEBROOT
# check it, then publish the same packages with the same keyring:
SP_REPO_URL=https://packages.example.com SP_KEYRING="$PWD/dist/release/1.1.0/keyring.asc" scripts/build-repo.sh dist/release/1.1.0/*.deb
scripts/upload.sh USER@HOST:WEBROOT
```

## Withdrawing a bad release

Publish a higher version. Deleting the bad one from the web host does not help: servers that have it keep it, apt does not downgrade, and a version number must never be used twice.

```sh
git revert <the bad commit>
scripts/release.sh 1.0.2
```

Then upload and check as usual. One exception to a plain revert: if the bad release added a database migration (a file in `internal/store/migrations/`), keep that file. The panel refuses to start with a database that is newer than the program.

Until you have published the fix, you can stop the spread by uploading the repository of before the release:

```sh
SP_REPO_DIR="$PWD/dist/repo.previous" scripts/upload.sh USER@HOST:WEBROOT
```

This only helps servers that have not yet read the new index: apt keeps a newer index it already has and ignores an older one.

On a single server, an older version can be installed by hand with `sudo apt-get install --allow-downgrades simple-panel=1.0.0`; unattended-upgrades will move it up again with the next run unless you also run `sudo apt-mark hold simple-panel`.

## Extending the key

Servers reject everything signed after the expiry date of the key they have. They get a new date only through a release, so extend the key and publish a release **months before** it expires. Put a reminder in your calendar for 18 months after creating the key.

```sh
gpg --list-secret-keys --with-fingerprint "<releases@example.com>"
gpg --quick-set-expire "$FPR" 2y
scripts/release.sh 1.3.0
```

Then upload, and back the key up again. After extending, always build a new release or rebuild the repository before uploading anything: an index signed before the extension does not verify against the new public key.

A server that missed this and is past the old date is repaired by running `install.sh` on it again. If the old date has passed before you release, `release.sh` refuses, because no server accepts the signature any more: publish with `SP_REPLACE_LOST_KEY=yes` and run `install.sh` on every server.

## Changing the key

To replace a key that still works, servers have to learn the new one from a release signed with the old one.

1. Create the new key, with its backup, as above, under another name:

```sh
gpg --quick-generate-key "simple-panel releases 2028 <releases-2028@example.com>" ed25519 sign 2y
NEW=$(gpg --list-secret-keys --with-colons "<releases-2028@example.com>" | awk -F: '/^fpr/ {print $10; exit}')
```

2. Publish a release that is signed with the old key and carries both:

```sh
SP_SIGNING_KEY="$FPR" SP_EXTRA_KEYS="$NEW" scripts/release.sh 1.4.0
```

3. Wait until your servers have it, at least a few weeks. **Every release published in the meantime must be built the same way**, with `SP_EXTRA_KEYS="$NEW"`: a release without it takes the new key away from the servers again, and step 4 would then lock them out.

```sh
SP_SIGNING_KEY="$FPR" SP_EXTRA_KEYS="$NEW" scripts/release.sh 1.4.1
```

4. From then on, sign with the new key, with `SP_EXTRA_KEYS` unset:

```sh
SP_SIGNING_KEY="$NEW" scripts/release.sh 1.5.0
```

5. Write the fingerprint of the new key into [Checking what you install](installation.md#checking-what-you-install), before the first release that is signed with it.

A server that was off during step 2 and 3 refuses the new signature. Run `install.sh` on it again.

## If the key is lost or stolen

**Lost** (no backup, or forgotten passphrase): you cannot publish to existing servers any more. Create a new key and build the repository with it and a new version. The script refuses a key the servers do not know unless you say that you mean it:

```sh
SP_SIGNING_KEY="$NEW" SP_REPLACE_LOST_KEY=yes scripts/release.sh 2.0.0
```

Upload it, and run `install.sh` again on **every** server. That replaces the key there; nothing else changes. Tell your users, because until then their servers get no updates of the panel.

**Stolen**, or you suspect it: treat it as worse than lost.

1. Make sure the thief cannot change the web host: change its passwords and SSH keys, and check the files on it against `dist/repo/`.
2. Create a new key and publish as for a lost one.
3. Run `install.sh` again on every server, and look at each for signs of intrusion. Do not rely on a release signed with the stolen key to hand out the new one: the thief can sign too.
4. Publish the revocation certificate where your users look, so that they know not to trust the old key. To mark it revoked in your own gpg, remove the colon that gpg puts before the certificate to prevent accidents, and import it:

```sh
sed 's/^:-----BEGIN/-----BEGIN/' /Volumes/USB/simple-panel-revocation.asc > /tmp/revoke.asc
gpg --import /tmp/revoke.asc
rm /tmp/revoke.asc
```

Revoking does not reach the servers by itself. Only replacing their keyring does.

## What an attacker can do

**With the web host alone** (no key):

- Replace `install.sh`. Every server installed or reinstalled with the one-line command from then on is entirely theirs, because the script runs as root and brings their own key. This is the biggest weakness of any `curl | bash` installer; protect the web host, its DNS and the domain account as carefully as a server.
- Withhold updates, by serving an old index or nothing. Servers keep what they have. apt does not go back to an older index than it has already read, but a new server could be given an old, validly signed one. The indexes carry no expiry date (`Valid-Until`), so nobody notices.
- See the addresses of the servers that ask.
- They cannot make an installed server install a changed package: apt checks the signature and the checksums.

**With the key alone:** nothing, as long as they cannot change what servers download.

**With the key and the web host** (or control over DNS and a certificate for the domain): root on every server with the panel, within a day or two. The apt preferences on a server allow only the package `simple-panel` from your repository, but that package's installation scripts run as root, so this is no protection against a thief of the key.

## What has been tried

Tried in the automated tests (`make check`, `make vm-test RUN=TestInstallFromLocalRepo`), with temporary keys without a passphrase, a repository served over plain HTTP on the test machine itself, and an arm64 Debian 13 virtual machine: building and signing the repository for both architectures; keeping older versions; `install.sh` on a clean server, twice; refusal of a repository signed with another key and of a changed package; a release with a throwaway key on this Mac, its upload to a local directory, apt reading that directory after an upload interrupted between the stages, and the refusal of the same version with other content, of another package and of another architecture (these need Docker and are skipped without it); an upgrade through `unattended-upgrade`; changing to a second key; running `install.sh` again after the key was replaced; removing the package.

Tried by hand with a temporary key in a temporary gpg directory: the gpg commands for listing, backing up, restoring, revoking (on a copy) and extending a key; that servers reject an index signed after the expiry of the key they hold, and keep a newer index when offered an older one; `upload.sh`, with its dry run, and the rsync command that downloads the repository, between local directories.

Tried in the automated tests with local directories: `upload-docs.sh`, with its dry run, next to a repository, before and after an upload of that.

**Not tried:** uploading the documentation to a real web host; the interactive passphrase questions of gpg; uploading to a real web host, or with `upload.sh` over SSH; installing over HTTPS from a real domain; installing on an amd64 server; `git push` of a tag; the staging procedure and `git revert` as written; uploading `dist/repo.previous/` to stop a bad release; publishing from staging to production; the manual downgrade and `apt-mark hold`.
