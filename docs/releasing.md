# Releasing simple-panel

This is for the owner of the project. It explains how to create the signing key, publish a release, and what to do when something goes wrong.

A release is a directory of static files: a signed apt repository and `install.sh`. You build it on your Mac, sign it there and upload it to a web server. Servers install the panel with `curl -fsSL https://DOMAIN/install.sh | sudo bash` and later get new versions by themselves through unattended-upgrades.

GitHub builds the same packages from the public code and attests where they come from, and the release script signs nothing unless they are the same as yours, byte for byte. So everybody can [check a package](installation.md#where-a-package-comes-from), and somebody who gets into your GitHub account still cannot sign one.

The signing key stays on your Mac and on your offline backup. It must never be on the web host, at GitHub, in this repository or on a server that runs the panel. Only its public part is in the repository, in `packaging/simple-panel-archive-keyring.asc`, because the packages bring it to the servers.

The examples use `packages.example.com` for the address and `releases@example.com` for the key. Replace both. What has and has not been tried is listed [at the end](#what-has-been-tried).

## What you need

- GnuPG, shellcheck, Go and the program of GitHub on your Mac (`brew install gnupg shellcheck go gh`), and Docker running. `gh` must be 2.102.0 or newer: older ones do not look closely enough at who has attested something. Log in once with `gh auth login`. The scripts only read at GitHub.
- Lima (`brew install lima`) only if you run the tests [on your computer](#running-the-tests-on-your-computer).
- The [settings at GitHub](#settings-at-github).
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

Put the public key into the source and commit it. A fork replaces the key of this project with its own that way:

```sh
SP_SIGNING_KEY="$FPR" scripts/keyring.sh packaging/simple-panel-archive-keyring.asc
```

Write its fingerprint into [Checking what you install](installation.md#checking-what-you-install) as well; a test compares the two.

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

## The tests before a release

GitHub runs the tests, and your Mac only builds, compares and signs. `release.sh` signs nothing unless GitHub has tested just the commit of the release, and all of it is green. Every release begins with this, which starts the tests for the commit that is checked out:

```sh
git push origin HEAD:refs/heads/vm/1.0.0
```

- **CI:** `make check`, `make test` on arm64, and all race tests.
- **VM tests:** every test in the source that changes a whole server, each in a new virtual machine. They take half an hour to an hour.

Do not count on the run of CI on `main`: the next merge ends it.

Then ask whether this commit could become the release. This builds, signs and changes nothing, and it matters because a tag cannot be taken back:

```sh
scripts/release.sh --check 1.0.0
```

It needs the same settings as the release itself, see [Publishing a release](#publishing-a-release). If the tests still run, it waits for them, for up to two hours. If something is missing or not green, it says which command starts it.

- **The results count for this commit only,** and GitHub keeps them for 14 days.
- **If a test has failed,** look at why before you repeat it, because a repeat replaces the logs. This gets its output and the journal of its virtual machine:

  ```sh
  gh run download ID --pattern 'share-*' --dir dist/vm-ID
  ```

  If it was a download that broke off, `gh run rerun ID --failed` repeats what has failed. That works for three days. A test that fails now and then can have found a mistake, so the script names each run that was not green at once.
- **One test upgrades a server from the newest release.** It has to be the one in `dist/repo/`. If you have given up a version whose tag is still there, the script says how to start the tests with the right one.
- **The first release of a fork** has nothing to upgrade from. Run the tests on your computer for it.
- **Known vulnerabilities** are the one thing that is looked up again on your computer, because the tests can be some days old.

Only who may write to the repository can start the tests. Everybody can see the results; there is nothing private in these machines.

What this protects against, and what it does not, is in [What the script checks at GitHub](#what-the-script-checks-at-github).

### What is tested on arm64

The tests in virtual machines at GitHub run on amd64 only. The arm64 computers of GitHub cannot start virtual machines, and in containers there the tests of SSH sessions, of the ports of sites and of the package fail, because a container is not a whole Debian with a kernel of its own.

For arm64, a release therefore has this from GitHub: the tests without a virtual machine (`make test`) on an arm64 computer, and a package that is the same byte for byte as the one that you have built. What nobody has tried is this package on a real Debian for arm64, and above all what depends on the processor: the filter of system calls for SSH sessions, and the rules of the kernel that keep sites apart. The script does not find out about that, so it does not say it either.

On a Mac with Apple silicon, the virtual machines are arm64. These commands try the most important things there before the tag. They need what [running the tests on your computer](#running-the-tests-on-your-computer) needs:

```sh
make vm-test BASE=clean RUN=TestUpgradeFromTheNewestRelease
make vm-test BASE=web JOBS=2 RUN='TestPackageInstall TestSitesAreIsolated TestNothingOfAnotherSiteIsInReach TestSiteSSH TestRedisBelongsToItsSite'
```

After a change of the sandboxes, use `--tests-here` as well. It has more tests, but not all of these: `TestSiteSSH` and `TestRedisBelongsToItsSite` are only in the commands above.

### Running the tests on your computer

`scripts/release.sh --tests-here 1.0.0` runs `make check` and `make vm-release-security JOBS=2` on your computer and does not ask GitHub for its tests. The packages of GitHub are still compared. `--without-github` always includes it, so nothing is signed that nobody has tested. To try them before the tag:

```sh
make check
make vm-release-security JOBS=2
```

- **What it needs:** Lima, Docker, GnuPG, 4 GB of free memory for two virtual machines, and network access for packages and once for a test S3 server that then runs locally. The release script looks for the programs and the two base machines before it builds anything, and makes the machines if they are missing. If one is out of date, it says which command replaces it.
- **How long it takes:** 23 minutes on a Mac with Apple silicon that did nothing else, for 26 tests, two at a time. If the base machines have to be made first, it takes longer. gpg asks for the passphrase only after them, so stay near. If nobody answers, run the script again.
- **There are more tests.** `make vm-security`, `make vm-panel-security` and `make vm-data-security`, each with `JOBS=2`, look at the same subjects in more depth. The run at GitHub has all of them.

Each case gets its own Lima clone. One of them has the newest release in `dist/repo/`, built from its tag, and is upgraded while visitors ask for pages: afterwards the sites must still be closed and separate, a backup of the release must come back, and the panel and cron must go on. Without a repository, the highest tag before this commit counts, and for the first release of all this one test is left out, with a warning. The clean machines also check the defaults of new sites, SSH confirmation, account recovery, firewall rules after a reboot, installation from a repository signed with temporary keys and recovery onto another clean machine. One upgrade stops after unpacking a test package and reboots before completing the configuration. That test and the one of the repository use packages built from the same commit with different test version numbers.

The machines with web packages try from inside of one site to reach everything of another one, and check the panel and agent permissions, isolation between sites, MariaDB grants, Redis after a crash and PHP resource accounting while another site serves requests. The checks cover revoking SSH access on one site and reusing a domain after deletion. Restic reads every pack in a local test backup before one shop is restored. The other shop must keep its own files, PHP session data, database and Redis queue. The tests also check that the agent refuses a snapshot of the wrong shop and that test secrets stay out of logs and list responses. The disk test checks how the panel recovers when space is freed. Sites still [share disk space](security.md).

If a test fails on your computer:

- **Read the output.** It names the log and the VM. The logs are in `dist/release/1.0.0/vm/` after a release, and in `dist/vm/` after the command alone. Those of a release stay until you build the same version again.
- **The VM goes on running,** with 2 GB of memory, so that you can look into it. With `JOBS=2` there can be two of them. Delete each with the command that is printed.
- **If a download has failed,** run the script again. It begins from the start, with the same tag.
- **If the test has found a mistake,** nothing was signed, but the tag is public. Correct it, and take the next number.

## Publishing a release

Versions are `1.2.0`, or `1.2.0-rc1` for a pre-release, which sorts before `1.2.0`. Every release needs a higher version than the one before: servers never go down to a lower one.

**Publish pre-releases to a [staging address](#trying-a-release-before-every-server-gets-it) only.** There is one suite, `stable`, and every server installs whatever is in it by itself.

Set this first, in the terminal in which you release:

```sh
FPR=$(gpg --list-secret-keys --with-colons "<releases@example.com>" | awk -F: '/^fpr/ {print $10; exit}')
export GPG_TTY=$(tty)
export SP_REPO_URL=https://packages.example.com
export SP_SIGNING_KEY="$FPR"
```

1. Commit and push everything you want in the release. Look at what is new since the last one, `git log -p v0.9.0..HEAD`: whatever is in this commit gets onto the servers, no matter who has written it. Have it [tested](#the-tests-before-a-release), and ask whether everything is there:

```sh
git push origin HEAD:refs/heads/vm/1.0.0
scripts/release.sh --check 1.0.0
```

2. Tag the commit and push the tag. **A tag that is pushed cannot be taken back.** GitHub begins to build then, which takes some minutes. Look first that `gh workflow list` shows the workflow Release as active. If `gh run list --workflow release.yml` shows nothing for the tag after ten minutes, GitHub has missed it, as it can for a repository that is quite new. Where a tag cannot be pushed again, take the next number:

```sh
git tag -a v1.0.0 -m "simple-panel 1.0.0"
git push origin v1.0.0
```

3. Build it here, compare and sign:

```sh
scripts/release.sh 1.0.0
```

If it stops before the end, for example because nobody has entered the passphrase, nothing was published: run it again with the same tag. If it has found a new vulnerability, correct that and take the next number, from step 1.

The script builds the commit that is checked out when it starts, which must have the tag, in a clone of its own, so you can go on working meanwhile: later edits and commits are not part of the release. It refuses uncommitted changes, a version that is not higher than every published one, a missing key, and a public key in the source that is not the one in your gpg. It also stops at once if Docker or GnuPG is missing, if the tag of the newest release is not in your clone, or if GitHub has not [tested this commit](#the-tests-before-a-release). It warns when a key expires within a year, and when it finds no repository in `dist/repo/` and starts a new one: after the first release that means you have lost it, so stop and [get it back](#keeping-the-repository).

It gets the packages that GitHub has built from the tag, and checks [who has attested them](#what-the-script-checks-at-github). It builds the same for amd64 and arm64 into `dist/release/1.0.0/` and compares every byte. Then it builds the documentation and adds the packages to the repository in `dist/repo/`. It replaces `dist/repo/` only when the new one is complete, signed and accepted by apt; the one it replaced stays in `dist/repo.previous/`. It refuses to sign with a key that the servers of the previous release would not accept, and prints the keys servers will trust: check that they are yours. Only the three highest versions stay in it, and the script names each one that it leaves out. It uploads nothing. While it runs, no other release and no upload can work with the same repository; if a script was killed, the next one says which lock to remove.

`SP_REPO_URL` is built into `install.sh`, and every server keeps using it. Choose the domain for good. The script refuses another address than the one in `dist/repo/install.sh`, so that the address of a test repository, left in the shell, does not send new servers there. If the repository really moves, set `SP_MOVE_REPOSITORY=yes` once and keep the old address working.

4. Upload. **Servers install this by themselves, and only a higher version replaces it.** Look first at what would be copied, then do it:

```sh
scripts/upload.sh --dry-run USER@HOST:WEBROOT
scripts/upload.sh USER@HOST:WEBROOT
```

`upload.sh` copies with rsync in the order that keeps the repository readable at every moment, and deletes nothing on the server. If it is interrupted, servers see either the previous release or the new one, both complete, and it says which; run it again. **Only after the upload,** once the new index is there, delete the packages at the destination that `dist/repo/` does not have any more: until then, servers can still ask for them.

If your host does not take rsync, upload the contents of `dist/repo/` by other means, in the same order, and do not delete the old files in `by-hash/` directories:

1. `pool/`
2. `dists/stable/main/`
3. `dists/stable/InRelease`, `dists/stable/Release` and `dists/stable/Release.gpg`
4. `install.sh` and `simple-panel-archive-keyring.asc`, last: after a [change of the signing key](#changing-the-key) the new installer only accepts the new key

5. Upload the documentation, see [The documentation](#the-documentation).
6. Check the release on the test server, see below. Check a package from the web host as [users can](installation.md#where-a-package-comes-from), too.

### If the build of GitHub is missing or different

- **It is still running:** wait, and run the script again. It says how to watch it.
- **It has failed because of GitHub,** for example a download: run it again on its page there. The tag stays.
- **It has failed because of the code, or the packages differ:** do not publish this version, and do not move the tag. Find out why first. The script keeps the packages of GitHub in `dist/release/1.0.0/github/`, next to yours. If nobody has tampered with anything, correct it and take the next number.
- **The attestation is wrong, or the tag is another commit there:** somebody else may be in your account. Look at its sessions, tokens and keys, and at the runs, before you do anything else.
- **GitHub does not answer:** wait. If a fix cannot wait, say so with `scripts/release.sh --without-github 1.0.0`. The script runs the tests on your computer then, and warns at the beginning and at the end, because nobody can check this release. Push the tag as soon as GitHub is back: it builds the same files, so its attestation counts for those that you have published. Check that with the command for users.
- **A fork without GitHub** always uses `--without-github`. One at GitHub sets `SP_GITHUB_REPO=OWNER/REPOSITORY`. The script warns if that is not the `origin` of the clone, because a variable that was left in the shell would have the wrong packages compared. GitHub attests only in public repositories, unless you pay for more.

Never use `--without-github` to get past a build that differs, and never `--tests-here` to get past a test that fails at GitHub.

### What the script checks at GitHub

Whoever can push to the repository can have GitHub attest any file: with a workflow of his own in a branch, or with a tag for other code. So `scripts/github-build.sh` only accepts an attestation that was made by `.github/workflows/release.yml` as it is in the commit of the release, for its tag and this commit, on a computer of GitHub. The workflow starts only for a pushed tag and gets no secrets and no cache. Its one job builds and attests, so the attestation also says on which computer the packages were built. `scripts/workflows_test.go` has the triggers and permissions of every workflow, and refuses an action that is not pinned by its commit.

For the tests, `scripts/github-tests.sh` does not go by the colour of a run. Each test has run for this commit, and its result is not from the cache of Go. What CI has compiled can be: other runs of the repository fill that cache. The script takes only runs of `.github/workflows/ci.yml` and `vm.yml` for the commit of the release, in this repository, and GitHub takes both files from that commit. A pull request does not count, because it is tested together with something else, and the daily run does not, because it leaves the tests out. Every job has to be green and on a computer of GitHub: one that was left out counts as green there. And the results of the VM tests have to name each test in the source once, as passed: somebody can start them with a few tests, and that is green as well. The upgrade must have begun with the newest release, built from the commit that its tag has here. If GitHub does not answer, nothing is signed.

**This protects against mistakes:** a release that nobody has tested, or only a part of it, another commit, a test that was left out. **It does not protect against somebody who has your GitHub account.** He cannot change what the tests of this commit do, but he can make GitHub say something else, for example with a computer of his own, a cache that he has filled, or simply a commit of his own whose tests are green. Against him stand the things that are only on your Mac: you look at what is new, you build it yourself and compare, and only you have the key.

### The version of Go

`toolchain` in `go.mod` is the one place for it: here, at GitHub and for everybody who builds a package. Go downloads this version if another one is installed. When a new one is out, change the line and commit it. Otherwise `make check` and the daily run at GitHub fail as soon as a vulnerability in the old one becomes known.

### Settings at GitHub

In the repository of this project, the tags `v*` can neither be moved nor deleted, the history of `main` cannot be rewritten, nobody is exempt from that, and only actions of GitHub itself may run. A fork should do the same, under **Settings, Rules, Rulesets** and **Settings, Actions, General**. So a tag that was wrong stays, also if nothing was published: correct the mistake and take the next number.

This makes it harder to misuse a stolen token. It does not replace the comparison, because somebody with all rights can switch it off.

### The documentation

The files in `docs/` are shown by the panel itself, and by a site for everybody who has no panel yet or whose server is gone. `release.sh` builds this site for the version of the release into `dist/release/1.0.0/docs/`. It belongs next to the repository, and this uploads it. Look first here as well:

```sh
SP_DOCS_DIR=dist/release/1.0.0/docs scripts/upload-docs.sh --dry-run USER@HOST:WEBROOT
SP_DOCS_DIR=dist/release/1.0.0/docs scripts/upload-docs.sh USER@HOST:WEBROOT
```

In `docs/demo/` is a demo of the panel: its real pages with made-up data, as files, so it needs no server and shows the version that it was built from. `make docs` makes it together with the documentation, and nothing in it is written by hand. The made-up data is in `internal/docs/demo`, where a new page of the panel has to be named: a test says so. Every language that is finished has its pages and its demo in a directory of its own, such as `docs/pl/`, and the site offers it on each page.

The script writes the home page, `index.html`, and makes `docs/` a copy of what was built. **Unlike `upload.sh`, it deletes what is in `docs/` and does not belong there,** so that no page stays that a new version does not have any more. It touches nothing else, so servers can go on reading the repository. Never put anything of your own into `docs/` on the web host. So that a wrong destination loses nothing, the script only goes to a place with the package repository, which has to be uploaded first, and only replaces a `docs/` that is empty or has the file `.simple-panel-docs`. Every documentation that `make docs` has built has this file.

Without rsync, delete `docs/` on the web host, and then upload the contents of `dist/release/1.0.0/docs/`, also the hidden file.

- **To correct a page without a release,** change it on top of the commit of the release, so that it does not describe what is not published yet. Then run `make docs VERSION=1.0.0` and `scripts/upload-docs.sh USER@HOST:WEBROOT`. The panel shows its own copy until the next release.
- **A pre-release** has its documentation at the staging address, together with its packages. The public one is always about the newest release.
- **After the release is withdrawn,** upload the documentation of the one before, from its own directory in `dist/release/`, until the next one is out.
- **The address is part of the program:** `internal/docs.Site`, for pages that nobody has to sign in for. If the site moves, change it there, in `README.md` and in `packaging/simple-panel-backup.service`. A test compares them.

**Update the translations before a release:** `make translated-docs TAG=pl` for each language names the pages whose English one has changed, and until somebody has looked at them, readers get some of them in English and the others with a warning.

### If GitHub Pages is the web host

The web root is a branch then. Check it out into a directory of its own, give that directory to both scripts in place of `USER@HOST:WEBROOT`, and commit and push the result. The branch needs the empty file `.nojekyll` in its root, so that GitHub changes and leaves out nothing:

```sh
git worktree add ../pages gh-pages
scripts/upload.sh ../pages
SP_DOCS_DIR=dist/release/1.0.0/docs scripts/upload-docs.sh ../pages
git -C ../pages status
```

### Keeping the repository

`dist/repo/` holds the last three versions. git does not track it, so keep a copy. If it is lost, download it from the web host before the next release:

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

A pre-release and its release cannot be the same commit: Go writes the version into the program and takes it from the tag, so the scripts refuse a commit with two versions. Give the release a commit of its own, or publish the version that you have tried, as here:

```sh
# after the tag was pushed and GitHub has built it:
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
```

Then tag, build, upload and check the next version as usual. One exception to a plain revert: if the bad release added a database migration (a file in `internal/store/migrations/`), keep that file. The panel refuses to start with a database that is newer than the program.

Until you have published the fix, you can stop the spread by uploading the repository of before the release:

```sh
SP_REPO_DIR="$PWD/dist/repo.previous" scripts/upload.sh USER@HOST:WEBROOT
```

This only helps servers that have not yet read the new index: apt keeps a newer index it already has and ignores an older one.

On a single server, an older version can be installed by hand with `sudo apt-get install --allow-downgrades simple-panel=1.0.0`; unattended-upgrades will move it up again with the next run unless you also run `sudo apt-mark hold simple-panel`. This only works for the three versions in the repository.

## Extending the key

Servers reject everything signed after the expiry date of the key they have. They get a new date only through a release, so extend the key and publish a release **months before** it expires. Put a reminder in your calendar for 18 months after creating the key.

```sh
gpg --list-secret-keys --with-fingerprint "<releases@example.com>"
gpg --quick-set-expire "$FPR" 2y
SP_SIGNING_KEY="$FPR" scripts/keyring.sh packaging/simple-panel-archive-keyring.asc
git commit -m "build: extend the signing key" packaging/simple-panel-archive-keyring.asc
```

Then publish a release from this commit as usual, and back the key up again. After extending, always build a new release or rebuild the repository before uploading anything: an index signed before the extension does not verify against the new public key.

A server that missed this and is past the old date is repaired by running `install.sh` on it again. If the old date has passed before you release, `release.sh` refuses, because no server accepts the signature any more: publish with `SP_REPLACE_LOST_KEY=yes` and run `install.sh` on every server.

## Changing the key

To replace a key that still works, servers have to learn the new one from a release signed with the old one.

1. Create the new key, with its backup, as above, under another name:

```sh
gpg --quick-generate-key "simple-panel releases 2028 <releases-2028@example.com>" ed25519 sign 2y
NEW=$(gpg --list-secret-keys --with-colons "<releases-2028@example.com>" | awk -F: '/^fpr/ {print $10; exit}')
```

2. Write both into the source, and the fingerprint of the new one next to the old one into [Checking what you install](installation.md#checking-what-you-install). Commit that, tag it as usual, and publish a release that is signed with the old key and carries both:

```sh
SP_SIGNING_KEY="$FPR" SP_EXTRA_KEYS="$NEW" scripts/keyring.sh packaging/simple-panel-archive-keyring.asc
# commit, tag and push, and then:
SP_SIGNING_KEY="$FPR" SP_EXTRA_KEYS="$NEW" scripts/release.sh 1.4.0
```

3. Wait until your servers have it, at least a few weeks. **Every release published in the meantime must be built the same way**, with `SP_EXTRA_KEYS="$NEW"`: a release without it takes the new key away from the servers again, and step 4 would then lock them out.

```sh
SP_SIGNING_KEY="$FPR" SP_EXTRA_KEYS="$NEW" scripts/release.sh 1.4.1
```

4. From then on, sign with the new key, with `SP_EXTRA_KEYS` unset. Take the old key out of the source and out of [Checking what you install](installation.md#checking-what-you-install) before that:

```sh
SP_SIGNING_KEY="$NEW" scripts/keyring.sh packaging/simple-panel-archive-keyring.asc
# commit, tag and push, and then:
SP_SIGNING_KEY="$NEW" scripts/release.sh 1.5.0
```

A server that was off during step 2 and 3 refuses the new signature. Run `install.sh` on it again.

## If the key is lost or stolen

**Lost** (no backup, or forgotten passphrase): you cannot publish to existing servers any more. Create a new key, put it into the source as [above](#creating-the-key), and build the repository with it and a new version, whose tag you push as usual. The script refuses a key the servers do not know unless you say that you mean it:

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

**With your GitHub account,** or with a token that can push:

- They can change the code, the workflows and the tags, and have GitHub build and attest what they have written. Installed servers take none of it, because it has no signature. The script notices another commit behind the tag, and an attestation from another workflow, tag or commit. It does not notice bad code that you tag yourself, so look at what is new before you do.
- They can delete the attestations, the builds and the results of the tests, or keep new ones from being made. That stops a release, and changes none.
- They can have the tests look green, so do not take them for a proof that nobody has changed the code.
- They can set a tag on a commit of their own, whose `release.yml` attests any file. The command for users takes the commit from the tag, so it only accepts what the workflow of that commit has built, and everybody can read there what that was. It still succeeds if that code is bad, and it says nothing about who has set the tag.
- **If GitHub Pages is the web host, they also have the web host,** with all that is said above, above all the installer for new servers. Only a web host with another account prevents that.

**With the key alone:** nothing, as long as they cannot change what servers download.

**With the key and the web host** (or control over DNS and a certificate for the domain): root on every server with the panel, within a day or two. The apt preferences on a server allow only the package `simple-panel` from your repository, but that package's installation scripts run as root, so this is no protection against a thief of the key.

## What has been tried

Tried in the automated tests (`make check`, `make vm-test RUN=TestInstallFromLocalRepo`), with temporary keys without a passphrase, a repository served over plain HTTP on the test machine itself, and an arm64 Debian 13 virtual machine: building and signing the repository for both architectures; keeping older versions; `install.sh` on a clean server, twice; refusal of a repository signed with another key and of a changed package; a release with a throwaway key on this Mac, its upload to a local directory, apt reading that directory after an upload interrupted between the stages, and the refusal of the same version with other content, of another package and of another architecture (these need Docker and are skipped without it); an upgrade through `unattended-upgrade`; changing to a second key; running `install.sh` again after the key was replaced; removing the package.

Tried by hand with a temporary key in a temporary gpg directory: the gpg commands for listing, backing up, restoring, revoking (on a copy) and extending a key; that servers reject an index signed after the expiry of the key they hold, and keep a newer index when offered an older one; `upload.sh`, with its dry run, and the rsync command that downloads the repository, between local directories.

Tried by hand: all [tests of `make vm-release-security`](#running-the-tests-on-your-computer) as one command, with Docker, from a clone in a temporary directory, on arm64.

Tried in the automated tests with a stand-in for GitHub: everything that `release.sh` refuses there. Tried by hand: the packages are the same, byte for byte, if they are built on macOS and on Linux, on arm64 and on amd64; the options of `gh attestation verify` that the script uses, with a package of another project.

Tried in the automated tests with local directories: `upload-docs.sh`, with its dry run, next to a repository, before and after an upload of that.

Tried with releases of this project: the workflow at GitHub, and `release.sh` with its build; the repository and the documentation on GitHub Pages, but copied there with git and not with the scripts for an upload; installing and updating over HTTPS from there.

**Not tried:** a release with the tests of GitHub, from the tag to the signature; the commands for arm64 above; `upload.sh` and `upload-docs.sh` with a real web host or over SSH; the interactive passphrase questions of gpg; the staging procedure and `git revert` as written; uploading `dist/repo.previous/` to stop a bad release; publishing from staging to production; the manual downgrade and `apt-mark hold`.
