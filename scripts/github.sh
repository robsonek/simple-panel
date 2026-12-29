#!/usr/bin/env bash
# For the scripts that ask GitHub, which source this file and have a function die:
#
#   repo       the repository, SP_GITHUB_REPO or robsonek/simple-panel
#   GH_HOST    that it is GitHub, whatever else gh knows
#
# It ends the script if gh is missing or too old. Must work with the bash 3.2 that ships with macOS.

repo=${SP_GITHUB_REPO:-robsonek/simple-panel}
[[ $repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || die "SP_GITHUB_REPO must be OWNER/REPOSITORY, not $repo"
export GH_HOST=github.com
command -v gh >/dev/null || die "gh is not installed (brew install gh)"
# Older ones take release.yml.x.yml for release.yml, and some succeed without an attestation.
have=$(gh --version | awk 'NR == 1 {print $3}')
if ! [[ $have =~ ^([0-9]+)\.([0-9]+)\. ]] || ((BASH_REMATCH[1] * 1000 + BASH_REMATCH[2] < 2102)); then
	die "gh must be 2.102.0 or newer, and is ${have:-unknown} (brew upgrade gh)"
fi
