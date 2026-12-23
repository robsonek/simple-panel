GOVULNCHECK_VERSION := v1.11.0
JOBS ?= 1

.PHONY: check fmt-check vet test vulncheck shellcheck verify-frontend vm-base vm-test

check: fmt-check vet test vulncheck shellcheck verify-frontend

fmt-check:
	@unformatted="$$(gofmt -l .)" || exit 1; \
	if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi

# The second run covers the VM tests, which only build for Linux.
vet:
	go vet ./...
	GOOS=linux go vet -tags vm ./...

test:
	go test ./...

vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

shellcheck:
	find . -name '*.sh' -not -path './dist/*' -not -path './.superpowers/*' -exec shellcheck {} +

# The vendored frontend files must be the ones web-vendor.lock records.
verify-frontend:
	scripts/vendor-frontend.sh verify

vm-base:
	test/vm/run.sh base

# RUN takes one test name or several in quotes; JOBS=2 runs two at a time.
vm-test:
	RUN='$(RUN)' JOBS='$(JOBS)' test/vm/run.sh test
