#!/usr/bin/env bash
# Makes sure that GitHub has tested a commit, before release.sh signs what is built from it:
#
#   scripts/github-tests.sh COMMIT NEWEST VERSION
#
# NEWEST is the release that servers have, from which the tests must have upgraded one, and VERSION the one that COMMIT is
# to become. Its own clone must have COMMIT checked out: from the source it knows which tests there are.
#
# Two workflows have to be green for just this commit, no matter in which branch:
#
#   ci.yml   "make check", "make test" on arm64 and every part of the race tests, after a push
#   vm.yml   all tests on virtual machines. Somebody can start it with a few of them, and it is green as well, so what
#            counts is a result for each test in the source
#
# GitHub takes the file of a workflow from the commit that it runs for, so no branch can bring another one. But that is
# only so after a push and after a start by hand: a pull request is tested together with what it goes into, and the
# daily run leaves the tests out. A job that was left out counts as green at GitHub, so every job is looked at.
#
# If one of them still runs, it waits. SP_GITHUB_REPO is as for github-build.sh.
#
# It changes nothing at GitHub. Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

die() {
	echo "github-tests.sh: $*" >&2
	exit 1
}

[ $# -eq 3 ] || die "usage: github-tests.sh COMMIT NEWEST VERSION"
commit=$1
newest=$2
branch=vm/$3
[[ $commit =~ ^[0-9a-f]{40}$ ]] || die "not a full commit: $commit"
[[ $newest =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "there is no earlier release that the tests at GitHub could upgrade from. Run them on this computer: --tests-here"
cd "$(dirname "$0")/.."
[ "$(git rev-parse HEAD)" = "$commit" ] && [ -z "$(git status --porcelain)" ] || die "this is not $commit, or something is changed"
# shellcheck source=scripts/github.sh
source scripts/github.sh

# How long it waits for runs that go on: a minute each time. All tests take half an hour to an hour.
most=120
again="gh workflow run vm.yml --repo $repo --ref $branch -f newest=$newest"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# runs_of WORKFLOW EVENTS prints the runs of a workflow for this commit, the newest first: number, status, conclusion, how
# often it was started, and branch. Those of a fork have the same commit as well.
runs_of() {
	gh api --paginate "repos/$repo/actions/runs?head_sha=$commit&per_page=100" --jq ".workflow_runs[] |
		select(.path == \".github/workflows/$1\" and .head_sha == \"$commit\" and .head_repository.id == .repository.id) |
		select(.event | IN($2)) | \"\(.id) \(.status) \(.conclusion) \(.run_attempt) \(.head_branch)\""
}

# jobs_of RUN prints the jobs of the last start of a run: conclusion, computer and name. If only what had failed was
# started again, GitHub copies the other jobs and leaves out the group of their computer. Such a copy counts as what it
# was at first: the job with the same name, computer and time in an earlier start.
jobs_of() {
	local jobs
	jobs=$(gh api --paginate "repos/$repo/actions/runs/$1/jobs?filter=all&per_page=100" --jq '.jobs[] |
		[.run_attempt, .conclusion, .runner_group_id // "none", .runner_group_name // "none", .runner_id // "none", .started_at // "none", .name] | map(tostring) | join("\t")') || return
	awk -F '\t' '
		{ line[NR] = $0; if ($1 + 0 > last) last = $1 + 0 }
		$3 == "0" && $4 == "GitHub Actions" { hosted[$1, $2, $5, $6, $7] = 1 }
		END {
			for (i = 1; i <= NR; i++) {
				split(line[i], f, "\t")
				if (f[1] + 0 != last) continue
				computer = "other"
				if ((f[1], f[2], f[5], f[6], f[7]) in hosted) computer = "hosted"
				if (f[3] == "none" && f[4] == "GitHub Actions" && f[5] != "none")
					for (a = 1; a < last; a++) if ((a, f[2], f[5], f[6], f[7]) in hosted) computer = "hosted"
				print f[2], computer, f[7]
			}
		}' <<<"$jobs"
}

# Each of the two says what is missing, or nothing. They return an error only if GitHub does not answer.

ci_lacks() {
	local jobs name
	jobs=$(jobs_of "$1") || return
	for name in check arm64 $(sed -n 's/^RACE_\([^ ]*\) =.*/\1/p' Makefile | grep -vx all | sed 's/\(.*\)/race.(\1)/'); do
		name=${name/./ }
		grep -qxF "success hosted $name" <<<"$jobs" || echo "the job \"$name\" was not green on a computer of GitHub"
	done
}

vm_lacks() {
	local jobs dir=$work/$1 file said
	jobs=$(jobs_of "$1") || return
	if grep -qv '^success hosted ' <<<"$jobs"; then # also if there is none, because that is an empty line here
		echo "a job was not green on a computer of GitHub"
		return
	fi
	rm -rf "$dir"
	mkdir -p "$dir/shares" "$dir/results"
	gh run download "$1" --repo "$repo" --pattern 'share-*' --dir "$dir/shares" >/dev/null || {
		said=$(gh api --paginate "repos/$repo/actions/runs/$1/artifacts?per_page=100" --jq '.artifacts[] | select(.name | startswith("share-")) | .expired') || return
		grep -qx false <<<"$said" && return 1 # they are there
		echo "GitHub does not have its results any more"
		return
	}
	while IFS= read -r file; do
		cp "$file" "$dir/results/"
	done < <(find "$dir/shares" -type f -name 'results-*.txt')
	said=$(go run ./test/vm/shares -check "$dir/results" 2>&1) || {
		echo "not all tests on virtual machines have passed: $(tail -n 2 <<<"$said" | grep '^shares: ' || tail -n 1 <<<"$said")"
		return
	}
	said=$(find "$dir/shares" -type f -name 'upgraded-from-*.txt' -exec cat {} + | sort -u)
	[ "$said" = "$newest $(git rev-parse "refs/tags/v$newest^{commit}")" ] ||
		echo "it has tried the upgrade from ${said:-an unknown version}, and servers have $newest"
}

# look WORKFLOW sets what there is for this commit: a run that has everything (green), one that goes on
# (goes), why others do not count (reasons), and what to do if there is nothing else (todo).
look() {
	local events='"push"' runs id status conclusion attempt ref url lacks repeat=
	green='' goes='' reasons='' todo="git push origin $commit:refs/heads/$branch"
	if [ "$1" = vm.yml ]; then
		events='"push", "workflow_dispatch"'
		# The push takes the highest tag, also if that version was given up. The second start ends the first one.
		[ "$(test/vm/run.sh newest)" = "$newest" ] || todo="$todo
  $again"
	fi
	runs=$(runs_of "$1" "$events") || return
	while read -r id status conclusion attempt ref; do
		[ -n "$id" ] || continue
		url=https://github.com/$repo/actions/runs/$id
		if [ "$status" != completed ]; then
			goes=$url
			continue
		fi
		if [ "$conclusion" != success ]; then
			reasons="$reasons
  $url has ended with: $conclusion"
			[ "$ref" != "$branch" ] || repeat=${repeat:-gh run rerun $id --repo $repo --failed}
			continue
		fi
		[ -z "$green" ] || continue
		# What a run that has ended lacks does not change while another one goes on.
		if [ ! -e "$work/$id-$attempt" ]; then
			if [ "$1" = ci.yml ]; then ci_lacks "$id"; else vm_lacks "$id"; fi >"$work/new" || return
			mv "$work/new" "$work/$id-$attempt"
		fi
		lacks=$(cat "$work/$id-$attempt")
		if [ -n "$lacks" ]; then
			reasons="$reasons
  $url: $lacks"
			[ "$ref" != "$branch" ] || [ "$1" != vm.yml ] || repeat=${repeat:-$again}
			continue
		fi
		green=$url
		[ "$attempt" = 1 ] || reasons="$reasons
  $url/attempts/1 was not green"
	done <<<"$runs"
	# If the branch has this commit already, a push starts nothing.
	todo=${repeat:-$todo}
}

# missing WHAT ends it, if no run has everything and none goes on. It says once that there is one.
missing() {
	[ -n "$green$goes" ] || die "GitHub has not run $1 for $commit.${reasons:+ These runs do not count:$reasons}
This starts what is missing:
  $todo"
	[ -n "$green" ] || case $said in *"$goes"*) ;; *) echo "Waiting for $goes" ;; esac
	said=$said$goes
}

said='' failures=0
for ((try = 0; try < most; try++)); do
	if look ci.yml; then
		missing '"make check" and the race tests'
		ci=$green others=$reasons waits=$goes
		if look vm.yml; then
			missing "all tests on virtual machines"
			failures=0
			if [ -n "$ci" ] && [ -n "$green" ]; then
				echo "GitHub has tested $commit:
  $ci
  $green"
				[ -z "$others$reasons" ] || echo "WARNING: not everything was green at once. Look at why:$others$reasons" >&2
				exit 0
			fi
			[ -n "$ci" ] || goes=$waits
			sleep 60
			continue
		fi
	fi
	failures=$((failures + 1))
	[ "$failures" -lt 5 ] || die "GitHub does not answer, so nobody knows whether $commit was tested. Try it again later. If this release has to do without GitHub: release.sh --without-github, which runs the tests on this computer, see docs/releasing.md."
	sleep 60
done
die "$goes still runs after $((most / 60)) hours. Look at it there, and run this again"
