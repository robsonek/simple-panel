GOVULNCHECK_VERSION := v1.11.0
GOLANGCI_LINT_VERSION := v2.16.0
ACTIONLINT_VERSION := v1.7.12
JOBS ?= 1
BASE ?= clean
ARCH ?= $(shell go env GOARCH)

# Everything runs with the version of Go in go.mod, which the packages are built with. So the
# search for vulnerabilities is about that one.
export GOTOOLCHAIN := $(shell awk '$$1 == "toolchain" {print $$2}' go.mod)
# The tools below are secured by the public database of checksums alone, so no setting for Go on
# this computer may turn that off.
export GOENV := off
unexport GOPROXY GOSUMDB GONOSUMDB GONOSUMCHECK GOPRIVATE GONOPROXY GOINSECURE

.PHONY: check fmt-check vet lint test race random browser-test vulncheck shellcheck actionlint verify-frontend deb docs language translated-docs vm-base vm-base-web vm-test vm-dev vm-dev-stop

check: fmt-check vet lint test vulncheck shellcheck actionlint verify-frontend

fmt-check:
	@unformatted="$$(gofmt -l .)" || exit 1; \
	if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

# The second run covers the VM tests, which only build for Linux.
vet:
	go vet ./...
	GOOS=linux go vet -tags vm ./...

# Finds mistakes that the compiler and vet let through, see .golangci.yml. The second run is as for
# vet: GOOS is only for the code that is looked at, and must not reach "go run" itself.
GOLANGCI_LINT := github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
lint:
	go run $(GOLANGCI_LINT) run ./...
	go run -exec 'env GOOS=linux' $(GOLANGCI_LINT) run --build-tags vm ./...

# The tests of the setup write many files, which takes longer than the ten minutes of go on
# a computer that is busy.
test:
	go test -timeout 30m ./...

# The tests of the program with the race detector, which CI runs next to "make check". Those of the
# scripts and of the VMs start no goroutines worth it. The random ones take one seed each, which has
# everything: they are slow here. CI runs the parts side by side, each as "make race PART=NAME". Those of
# the pages are divided by their names, so that no part takes much longer than the others.
RACE_all = ./cmd/... ./internal/...
RACE_agent = ./internal/agent
RACE_web-1 = -run '^Test[A-M]' ./internal/web
RACE_web-2 = -skip '^Test([A-M]|The)' ./internal/web
RACE_web-3 = -run '^TestThe' -skip 'Language$$' ./internal/web
RACE_web-4 = -run '^TestThe.*Language$$' ./internal/web
RACE_rest = $$(go list ./cmd/... ./internal/... | grep -vE '/internal/(agent|web)$$')
PART ?= all
race:
	RANDOM_SEEDS=1 go test -race -timeout 30m $(or $(RACE_$(PART)),$(error the race tests have no part "$(PART)"))

# The tests that do random things, with many other seeds than those few that "make test" takes: from
# FROM on, by default other ones each time. 100 seeds take about four minutes. A failure names its
# seed, and internal/randomtest says how to repeat it.
SEEDS ?= 500
FROM ?= $(shell date +%s)
random:
	RANDOM_SEEDS='$(SEEDS)' RANDOM_FROM='$(FROM)' go test -count=1 -timeout 24h -run '^TestRandom' ./internal/...

# Passkeys in a real browser, a Chrome or Chromium that is on this computer. BROWSER is its path.
browser-test:
	BROWSER='$(BROWSER)' scripts/browser-test.sh

vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

shellcheck:
	find . -name '*.sh' -not -path './dist/*' -not -path './.superpowers/*' -exec shellcheck {} +
	shellcheck packaging/postinst packaging/prerm packaging/postrm

# Mistakes in the workflows of GitHub. What they may do is in scripts/workflows_test.go.
actionlint:
	go run github.com/rhysd/actionlint/cmd/actionlint@$(ACTIONLINT_VERSION)

# The vendored frontend files must be the ones web-vendor.lock records.
verify-frontend:
	scripts/vendor-frontend.sh verify

# The package dist/simple-panel_<version>_<arch>.deb. VERSION is derived from git
# unless given. KEYRING is the public key of the package repository, which a
# release ships; OUT is the directory, by default dist.
deb:
	ARCH='$(ARCH)' VERSION='$(VERSION)' OUT='$(OUT)' KEYRING='$(KEYRING)' scripts/build-deb.sh

# The documentation as a site, with a demo of the panel, in dist/docs unless OUT is another directory. UNFINISHED=de
# adds a language that is not finished, to look at its pages and its demo in docs/de. What is published has only finished ones.
# VERSION is what the documentation says that it is about, which only a release gives.
docs:
	go run ./internal/docs/site -version '$(VERSION)' -icon internal/web/static/icon.svg -unfinished '$(UNFINISHED)' '$(or $(OUT),dist/docs)'

# For whoever translates the panel: TAG=de makes the directory of a language, or says what one that is there lacks and what is
# wrong with it. DONE=login notes that the texts of this file fit the present English ones, DONE=all that
# all do, and DONE=login.title the same of a single one, which is the only way if its English one has changed since. See docs/translating.md.
language:
	go run ./internal/web/texts/translate -done '$(DONE)' '$(TAG)'

# The same for the documentation: what a language lacks, what is wrong, and what has changed in English since. DONE="php sites" notes
# that these pages fit the present English ones.
translated-docs:
	TAG='$(TAG)' DONE='$(DONE)' scripts/translated-docs.sh

vm-base:
	test/vm/run.sh base

# A clone of the base VM with nginx, PHP and MariaDB (test/vm/web-packages.txt).
vm-base-web:
	test/vm/run.sh base-web

# RUN takes one test name or several in quotes; JOBS=2 runs two at a time.
# Tests that call needWebBase also need BASE=web.
vm-test:
	RUN='$(RUN)' BASE='$(BASE)' JOBS='$(JOBS)' test/vm/run.sh test

# Local release checks on disposable Debian machines. Each case gets a fresh clone.
VM_SECURITY_TESTS := TestNothingOfAnotherSiteIsInReach TestSitesAreIsolated \
	TestProcessesOfASiteStayInTheirSandbox TestSiteBackgroundPrivileges TestSiteSSH \
	TestProgramsBelongToTheirSite TestPausesBelongToTheirSite TestRedisBelongsToItsSite TestSiteReloadBelongsToItsSite \
	TestProxyTargetsThatAnotherSiteCouldTake TestProxyNeverReachesMetadataServices \
	TestAgentRejectsOtherUsers TestSiteFSRunsAsTheSiteUser TestSiteFSCannotEscape \
	TestSiteUserCannotFreezeTheAgent TestASiteCannotFillTheSwap \
	TestPHPSiteProcessIsolation TestPHPKernelProtection TestPHPSiteLimits \
	TestPHPSessionAndTemporaryFiles TestPHPSocketPermissionsInSiteStatus TestRevokingAccessToOneSite \
	TestDatabases TestRedisIsolationAfterACrash TestPHPCrashLeavesTheOtherSiteRunning \
	TestSaturatedSiteDoesNotStopOthers TestRestoreLeavesTheOtherShopRunning \
	TestRecreatedSiteStartsEmpty TestDatabaseGrantsAfterRestore TestPostgresRestoreWithAnIntruder

.PHONY: vm-security vm-panel-security
vm-security:
	$(MAKE) vm-test BASE=web RUN='$(VM_SECURITY_TESTS)'

vm-panel-security:
	$(MAKE) vm-test BASE=clean RUN='TestInstallFromLocalRepo TestSetupInterrupted TestSetupFirewallRules TestSetupTLSPanelSession TestSetupAccountRecovery TestPackageStatusWithBackups'
	$(MAKE) vm-test BASE=web RUN=TestTLSForSites

VM_DATA_TESTS := TestPackageAgentRestartDuringARestore TestBackupUndoLeavesWhatRootHasMade \
	TestRestoreFromASlowS3 TestRestoreAfterS3Disconnect TestPackageAStartWithoutTheRules TestNetworkInThePanel \
	TestNewPasswordThatWasGivenUp TestNewPasswordWhileTheSiteHoldsALock TestTLSForSites TestPrivateLogsAfterRotation

.PHONY: vm-data-security
vm-data-security:
	$(MAKE) vm-test BASE=clean RUN=TestPackageMailsAboutTheBackupOfASite
	$(MAKE) vm-test BASE=web RUN='$(VM_DATA_TESTS)'

# Before signing a release, check the candidate in disposable guests. Run the
# batches in order so JOBS bounds the number of guests even under make -j.
VM_RELEASE_CLEAN := TestDisasterRecovery TestInstallFromLocalRepo \
	TestPackageResumeAfterUnpack TestSetupFreshSiteDefaults TestSetupFreshAdminHandover TestSetupAccountRecovery
VM_RELEASE_WEB := TestNothingOfAnotherSiteIsInReach TestSitesAreIsolated \
	TestPackageInstall TestPHPSiteLimits TestRedisIsolationAfterACrash \
	TestDatabaseGrantsAfterRestore TestRestoreLeavesTheOtherShopRunning TestPackageOnAFullDisk \
	TestPHPSiteProcessIsolation TestSiteBackgroundPrivileges TestPHPWorkStaysWithOneSite \
	TestPHPSessionAndTemporaryFiles TestPHPSocketPermissionsInSiteStatus TestRevokingAccessToOneSite \
	TestRecreatedSiteStartsEmpty TestAgentRejectsOtherUsers TestSiteFSRunsAsTheSiteUser TestFsopRefusesToRunAsRoot TestPackageAgentSandbox

.PHONY: vm-release-security
vm-release-security:
	$(MAKE) vm-test BASE=clean RUN='$(VM_RELEASE_CLEAN)'
	$(MAKE) vm-test BASE=web RUN='$(VM_RELEASE_WEB)'

# The panel with nginx and PHP in a VM of its own, for a browser on this machine.
# Run it again to replace the program and keep the data.
vm-dev:
	PORT='$(PORT)' test/vm/run.sh dev

vm-dev-stop:
	test/vm/run.sh dev-stop
