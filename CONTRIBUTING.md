# Contributing

## Reporting a mistake

[Open an issue](https://github.com/robsonek/simple-panel/issues/new/choose) and say what you did, what happened and which version you have. If it is about security, [report it in private](SECURITY.md).

If you have a question, look into [the documentation](https://robsonek.github.io/simple-panel/docs/) first. If the answer is missing there or hard to understand, that is a mistake as well.

## Proposing a change

Send a small repair as a pull request right away. For anything larger, open an issue first and say what you need it for, so that you do no work that does not fit in. The panel stays small on purpose: [what it does not do](https://robsonek.github.io/simple-panel/docs/index.html#what-the-panel-does-not-do) is left out by decision.

One pull request is about one thing. It has tests that fail without the change, and if users see or do something differently, the pages in `docs/` say so in the same commit. Texts, code, comments and commits are in English.

## Building and testing

You need Go and `shellcheck`. There is no npm and no build of a frontend.

```sh
make check    # formatting, linters, tests and known vulnerabilities
make docs     # the documentation as a site with a demo of the panel, in dist/docs
make vm-dev   # the panel in a virtual machine, for a browser at localhost:18080
```

`make check` has to pass. GitHub runs it for every pull request, and next to it the tests with the race detector (`make race`).

What changes a server is tested on a real Debian 13 in virtual machines with [Lima](https://lima-vm.io):

```sh
make vm-base vm-base-web                        # once
make vm-test RUN=TestSitesAreIsolated BASE=web  # one test
```

The machines have the processor of your computer: arm64 on a Mac, amd64 or arm64 (not tried) on Linux. On Linux, Lima needs QEMU and KVM: on Debian the packages `qemu-system-x86` (`qemu-system-arm` on arm64), `qemu-utils` and `ovmf` (`qemu-efi-aarch64`), and your user in the group `kvm`.

Without Lima, push to a branch `vm/NAME` in your fork: GitHub then runs all of these tests, which takes about half an hour. Nothing runs them for a pull request, so say in yours which ones you have run.

`make vm-security`, `make vm-panel-security` and `make vm-data-security` are lists of them about the isolation of sites, the access to the panel, and restores and secrets. The second one also needs Docker and GnuPG. [Releasing](docs/releasing.md#security-checks-before-signing) has the list that every release has to pass.

## The rules that matter most

- **Isolation comes first.** A site that somebody has taken over must reach neither root nor the panel nor another site. Test each new feature from inside of such a site.
- **Only typed operations.** The part that runs as root answers a fixed list of operations and checks every request again. There is none such as "run this command" or "write this file", and none will be added.
- **No shell.** Programs are started by `internal/sysrun`, with an absolute path and a list of arguments.
- **Root opens no path inside the directory of a site,** because the site could put a link there.
- **An update breaks no server.** Configuration is tested before it is used, and the previous one comes back if something fails.

[CLAUDE.md](CLAUDE.md) has the architecture and all other rules, with their reasons. It is written for people and for programs that write code.

## Translations

The panel can have more languages, and you need no knowledge of Go for that. [Translating the panel](docs/translating.md) has every step.

## License

What you contribute is published under the [MIT license](LICENSE) of the project.
