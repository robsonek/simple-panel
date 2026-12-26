# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

simple-panel is a hosting control panel for Debian 13 only: isolated PHP sites behind nginx, MariaDB, Let's Encrypt, cron jobs, SSH/SFTP, a firewall and backups. One Go binary, no npm, no frontend build. Everything in the program (UI, messages, comments, commits) is English only, and there are no translations.

## Commands

```sh
make check                                      # all that CI runs but "make race": gofmt, vet, golangci-lint, tests, govulncheck, shellcheck, vendored frontend files
go test ./internal/agent -run 'TestName$'       # one unit test
go test ./internal/agent -run 'TestName$' -update   # rewrite golden files (internal/agent and internal/setup only)
GOOS=linux go vet -tags vm ./...                # the VM tests only build for Linux
make lint                                       # golangci-lint alone, for both systems; .golangci.yml says why each linter is there
make random SEEDS=500                           # many other seeds of the TestRandom tests, which compare walks through sites, backups and certificates with a model
make deb ARCH=amd64                             # dist/simple-panel_<version>_<arch>.deb
```

Tests on a real Debian 13 run in disposable Lima VMs and not in CI. They have the build tag `vm` and run as root inside the VM:

```sh
make vm-base vm-base-web                        # once: the base VMs that every test clones
make vm-test RUN=TestName                       # one test in a clone of its own
make vm-test RUN='TestA TestB' BASE=web JOBS=2  # BASE=web for tests that call needWebBase; at most two VMs at a time
make vm-dev                                     # the panel in a VM, for a browser at localhost:18080; again to replace the program
make vm-dev-stop
```

`test/vm/run.sh` decides from the name of a test what its VM gets (`needs_packages`, `needs_released`, `needs_repos`, `needs_pebble`, `needs_s3`), so names such as `*Package*`, `*TLS*` and `*Backup*` have an effect. A clone is deleted when its test passes and kept when it fails. Tests named `*UpgradeFrom020*` and the like begin with the package of that release, which is built from its tag. Tests named `*InstallFrom*` and `scripts/build-repo.sh` also need Docker and gpg.

`make docs` builds the documentation as a static site into `dist/docs`. `docs/releasing.md` describes releases (`scripts/release.sh`) and how this site is published.

The other files in `docs/` are for users: the panel shows them below `/docs`, for the version that is installed, and the site for everybody else. A change of what a user sees or does belongs there in the same commit.

## Architecture

The binary has two long-running roles with a security boundary between them:

- `serve` (`internal/web`, `auth`, `store`, `jobs`) is the web panel. It runs as the user `simple-panel` without root or sudo, keeps the desired state in SQLite and sits behind nginx, which asks for a Basic Auth password first, on port 8443.
- `agent` (`internal/agent`, `apt`) runs as root and answers a fixed list of typed operations on a Unix socket, only to the user of the panel. It trusts neither the panel nor the sites, and validates every request again.

`internal/api` is the contract between them: operation names and request types. `internal/rpc` transports it: one request per connection, JSON lines, any number of progress messages and then a result or an error. `internal/setup` (the installer and the commands of root for access) and the backup commands in `cmd/simple-panel` run as root without the agent, and share its packages and locks.

How a change travels: a form in `internal/web` saves the new desired state and a job in one transaction, `jobs.Queue` sends the job to the agent, and the agent brings the server to the state in the request. A request always carries the full description of a site (`api.SiteSpec`), not a difference, so repeating it is safe. The agent keeps what it last applied in `/etc/simple-panel/sites/<domain>.json`; the pages compare this with the real files and, by its `Fingerprint`, with the settings of the panel, and show differences.

The queue runs most jobs one at a time, and those of `api.LongRunning` next to them. `jobs.plan` decides which job waits for which other one, by what each of them needs (a site, MariaDB, the packages, a version of PHP), and the page of a job says it. A new operation that can take minutes belongs into `api.LongRunning` and is registered with `rpc.HandleLong`; one that needs something that others can take away belongs into `needs`.

All files from templates are written through `writeFile`, a `change` or `RecordWritten`, which first record the hash of the new content in `/var/lib/simple-panel/written`. When it starts and every six hours, the agent renders everything again (`RenewFiles`): what has a known hash is replaced, tested and rolled back per part and per site, and what somebody has changed by hand stays, is shown, and is only written again after a code. `writeFile` and a `change` refuse or leave out such a file by themselves, unless the context is one of `overwriting`, which names each file in the job; `TestWhoMayReplaceAFile` lists everybody who may do that, with the reason. A new file from a template belongs into `ownFiles`, and into `templateFiles` of a site or `serverFiles`. Whoever writes a file with what is on the disk and one thing changed uses `derived`, or the work of somebody would be recorded as that of the panel and be gone after the next start. An operation about something else leaves a file alone that is `handmade`.

Updates of packages are installed by `simple-panel run-updates` in a systemd service of its own, because the package of the panel restarts both roles. Such an operation is listed in `api.GoingOn`: the queue sends the same request again after a restart, and the agent answers with all progress from the start and the outcome. The agent looks for updates and renews the pinned keys by itself (`KeepUpdates`), and `internal/apt` knows what unattended-upgrades really does.

Each site has a system user, `/var/www/<domain>`, a virtual host, and for PHP an own PHP-FPM service that is started by its socket. Their configuration comes from `internal/agent/templates`. PHP and cron jobs of a site share one sandbox and one slice (`sandbox.tmpl`), SSH sessions have their own (`ssh-session.sh` and `user.slice.tmpl`), so a new restriction usually has to go into both. Each of them sees only its own processes and no other site. What the agent runs as the user of a site, such as `fsop`, runs outside of these sandboxes.

A site with PHP can also have instances of Redis (`internal/agent/redis.go`). Each is a service in the slice of the site, without network, in a stricter sandbox that shares the block `hidden` of `sandbox.tmpl`, and only the site reaches its socket, which lies next to its data (`api.RedisSocket`). An instance reads at its start only what it has written in the way that its configuration names, a log or a copy. So before that file changes, the running instance writes everything anew (`adaptRedis`), and what counts for it is the file and never the record. How long an instance writes, reads or stops, the site decides: that is waited for with the lock of the site alone, before `changeLock` or in `turnRedis` after the renewal of all sites. With `changeLock` everything about an instance has `redisPatience`, services are started and restarted with `--no-block`, and what is not ready by then is reported and tried again. The agent asks an instance only through `simple-panel ask-redis` (`internal/redis`) with the rights of the site, and trouble with one never keeps the rest of the site from being changed. Everything about the supplier of the packages is in `internal/apt/redis.go`; the repository is only on servers where a site has wanted an instance. `/var/lib/simple-panel/redis-installed` tells the server that the panel has installed from one of the owner: only for its own does the agent keep the service of the package masked (`guardRedis`). In the panel (`internal/store/redis.go`, `internal/web/redis.go`) the names of instances come back, unlike the numbers of cron jobs, so none can be added again before its removal is known to have succeeded: the new one would get the data of the old one. A new one is named in `RedisApply.New`, and the agent refuses it if the server has it, because nobody has seen that. A request has only the instance that somebody has just added, saved or removed, because another one can be different on the server; only "Apply it again" sends all, and says what that changes. The pages compare what the panel wants with what the agent has applied, and the lines to copy and the question for a removal follow the server. The kind of a site only chooses the lines that the tab offers to copy.

A site with PHP can also have programs that run all the time, such as a worker of a queue (`internal/agent/programs.go`). Each is a service in the slice and in the sandbox of the site, and its first process is a shell script (`program-run.sh`) and never the program of the panel, so that an update of the panel restarts none and they go on without the panel. Only this script gets the signal to end, and passes it on to the command alone. How long a program then takes, for at most `StopMinutes`, how often it ends and what it writes, the site decides. So nobody waits for one with `changeLock`: a restart is only asked for, and systemd starts the program after its end with the files that are there then. A program that goes, or whose site is restored, deleted or disabled, has only `programGrace`: whoever waits for it does that without the lock and then kills it, and for a disabled site, which can be one that was taken over, `program-end.sh` does it by itself (`hurry`). Before a restore changes anything, the units are disabled, so that no program begins on half of it after a power cut. Restarts and stops need `--job-mode=ignore-dependencies` (`systemctlPrograms`), or a restart of MariaDB would wait until the last program has finished its work. `program-end.sh` runs as root around each end: it waits for that itself, because systemd often kills right after a signal with `PrivatePIDs`, sends the signal only once the first process has asked for it, because the kernel would throw it away before, keeps the time limits, also that for a restart of the server, and records crashes in `/run/simple-panel-programs`. The script of the site shortens the log, because root would have to read what the site has made of it.

## Rules that the code relies on

- The agent never gets an operation such as "run this command" or "write this file". A new feature is a new typed operation.
- Only `internal/sysrun` starts processes: absolute path plus argument list, no shell. `cron-run`, which runs as the user of the site, is the one exception.
- Root never opens a path inside `/var/www/<domain>`, because the site could swap it for a link. `sysrun.SiteFS` does that in a child process with the rights of the site. `WriteFile` and `Txn` are for directories that only root can write.
- Values that end up in paths, configuration, SQL or arguments have a type of `internal/ident`, validated by `ParseX` and when decoded from JSON. JSON cannot notice a missing field, so `ident.RequireSet` runs on every decoded request.
- Files are changed through a `sysrun.Txn`, tested (`nginx -t`, `php-fpm --test`, `sshd -t`) and then activated. On an error the previous files come back and the services are reloaded.
- Operations are registered with `rpc.HandleRead` (changes nothing, runs in parallel), `rpc.Handle` (one at a time) or `rpc.HandleLong` (hours, next to the others). An operation that waits for a lock uses `rpc.Waiting` and calls `begin` afterwards, so that it never starts for a client that has left.
- Locks are taken in the order `SetupLock` (commands of root), `placesLock`, `siteLock`, `databaseLock`, `restoringLock`, `changeLock`, repository of the backups; the comments at the top of `internal/agent/backup.go`, in `mariadblock.go` and in `phpext.go` say what each one is for. The removal of a PHP version has `changeLock` already and tries `removalLock`, `restoringLock` and `extendingLock` of the version, in this order, for five seconds each. The lock for the installation of Redis comes before `changeLock` as well, and whoever has it otherwise only tries `databaseLock`, as all work with packages does. `certbotLock` is given back before `changeLock` is taken; whoever has `changeLock` tries `certbotLock` or `databaseLock` for at most a second and then does without. The lock of a cron job that may overlap, the file `ID.skipped` next to its record, comes after `changeLock`: `cron-start.sh` holds it while it starts a run and takes no other lock, and the agent waits for it once the table of cron has changed and before it stops the runs, so that no start adds one afterwards. What was read before a lock may be wrong once it is there: read it again, or compare its ID. `changeLock` is also held by commands of root and by whatever has nginx read its files, so never wait for something slow such as apt or certbot while holding it: `onceFree` gives it back and begins again with all checks. The removal of packages and the deletion of a site cannot avoid it, so operations wait for up to half an hour (`acquireSaying`) and say so.
- The error of an operation reaches the panel only as an `*rpc.Error`. The details of any other error stay in the log and must not contain secrets. Secrets never go into arguments, job messages or world-readable files.
- The records of the agent (`databases.json`, `accounts.json`, those of cron jobs) are written before what they describe is created or changed, and removed after it is gone, so an interrupted step is always known. A database has an ID for each creation and counts its passwords, so a request about an earlier one is refused.
- `simple-panel setup` can run again at any time, and every step then repairs what is broken, leaves what the owner has changed on purpose, and names it: see `Setup.Run`. A new service needs all of that, and a look in `result`.
- An error never means that nothing is wrong: what cannot be found out is returned, or said as unknown. The linters look for this and allow no finding. One that is right as it is gets a rule in `.golangci.yml` for its whole kind, `_ = f() // why`, or `//nolint:LINTER // why`; the limit for the complexity of a function there only goes down.
- Never edit a migration in `internal/store/migrations` that a database may have applied; add the next number.
- Destructive actions in the panel, and whatever gives lasting access or stops protection, need a fresh authentication code (`destructive(...)` in `internal/web/server.go`), and the job names exactly the thing that was confirmed. `TestWhichRoutesNeedACode` lists every POST route.
- A GET never changes anything on the server or in the panel for the user: links from other sites open pages with the session (`loadAgain` in `internal/web/middleware.go`), so for a GET the session cookie protects nothing.
- A setting of apt in a file of the owner counts more than one of the panel: name it on the page of the server, do not change it. The security updates of Debian cannot be turned off in the panel.
- Whoever controls the panel's process can ask the agent for anything, as often as he likes. What interrupts sites or keeps the server busy has a limit in the agent (`internal/agent/limits.go`, `api.RebootAfter`), and refuses with the command for SSH. An installation gets the list that the page has shown and installs nothing else: apt asks `simple-panel hook packages` right before dpkg begins (`internal/apt/guard.go`). An installation or repair for something else, such as PHP, updates nothing that was cut off without such a list, and its message leads to the page Server. Whatever of `internal/apt` can run scripts of packages demands an `apt.Runner`, and the only one (`sparingRunner`) holds `databaseLock` while packages of MariaDB can be worked on; `TestWhoCanChangePackages` finds another one, and whoever starts apt or dpkg past it.
- `server.status` is asked by every page, so it only has what can be had at once. What takes longer is an operation of its own, for the dashboard or the page of the server. A warning that cannot be checked says so.
- While it is not certain that the running sshd knows the rules for the users of sites, their accounts have no shell and are expired (`shutOut`), because a site can write its own `~/.ssh/authorized_keys` and a forwarding needs no shell. PHP and cron jobs go on with an expired account.
- What the server has and the list of the panel has not (rules of the firewall, cron jobs, SSH keys) stays until somebody deletes it by name: a request says in `Remove` what goes.
- Accounts of the panel are only created, reset and deleted by root (`simple-panel user`). Whoever has taken over a session must not get an account that stays.
- Whatever changes SSH or the firewall must not lock the owner out: if it is not certain that the present connection stays possible, stop before any change.
- The frontend libraries are committed and pinned in `web-vendor.lock`; change them only with `scripts/vendor-frontend.sh update NAME VERSION`.
- Shell scripts that run on the developer's machine must work with the bash 3.2 of macOS.

## Documentation

- `docs/files.go` embeds the pages, and `internal/docs` has the navigation and makes HTML of them. A new page belongs into both; what is only for developers belongs into `forDevelopers` in its test.
- Links are written as GitHub follows them (`backups.md#restoring-a-site`), and a wrong one, HTML and images are errors that the tests find. A heading that is renamed changes its anchor: the links of the panel are in `help` in `internal/web/docs.go`, and a new page of the panel needs an entry there.
- The names of tabs, buttons and fields are bold in the pages and written as in the panel. `TestBoldNamesAreThoseOfThePanel` finds one that has changed. Bold text that is no name ends with a punctuation mark.
- The VM tests run commands from `backups.md`, `recovery.md`, `php-without-sury.md`, `laravel.md`, `wordpress.md` and `deployment.md` as they stand there, also the `deploy.php` of the last one, with a real Laravel, WordPress and Deployer. The lines for Redis they take from the page of the panel.
- Write for the owner of a server who is no administrator: first what to do, then why, and only what the present version can do.

## Conventions

- Pages use `.form-card .card-body` with an `h2` as direct child: the heading stands on the left and the content fills the rest of the width. Cards get no `max-width`.
- Times are written in UTC as `2 Jan 2006, 15:04 UTC` or with the block `time`; `app.js` shows them in the time zone of the browser. What is about the schedules of cron jobs keeps the zone of the server, within `data-times="server"`.
- Do not write prose in Markdown with hard line breaks at a fixed column; one paragraph or list item is one line.
- Commits and pull requests carry no `Co-Authored-By` and no "Generated with" lines.
