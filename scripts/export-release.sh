#!/usr/bin/env bash
# Prepares the files of one public release from a source commit of the
# development repository, whose checkout holds this script.
#
#   scripts/export-release.sh [--scan-only] <source-commit> <public-checkout>
#
# The public checkout must be the root of a clean git work tree. Its files
# become those of the source commit, except for the paths listed in
# export-release.list beside this script. The files the public commit would
# hold are then scanned with guard, with gitleaks and for the development
# repository's name and address, none of them with this repository's
# exceptions. After clean scans the commands of AGENTS.md's Checks section
# run in the public checkout; --scan-only stops before them.
#
# The result is left staged in the public checkout, after a failure too.
# The script never commits, tags, pushes or fetches, and uses no git remote.
# The checks are the project's own commands: go may download a module that
# is missing from its cache.
#
# exit 0: the scans and the checks passed (--scan-only: the scans).
# exit 1: refused, a scan hit, a scanner that could not run, a failed check.
# exit 2: wrong usage.
set -euo pipefail

say() { printf 'export-release: %s\n' "$*"; }
warn() { printf 'export-release: %s\n' "$*" >&2; }
die() { warn "$@"; exit 1; }
usage() {
  echo 'usage: scripts/export-release.sh [--scan-only] <source-commit> <public-checkout>' >&2
  exit 2
}

scan_only=false
commit_arg=
public_arg=
for arg in "$@"; do
  case $arg in
    --scan-only) scan_only=true ;;
    -* | '') usage ;;
    *)
      if [ -z "$commit_arg" ]; then
        commit_arg=$arg
      elif [ -z "$public_arg" ]; then
        public_arg=$arg
      else
        usage
      fi
      ;;
  esac
done
[ -n "$public_arg" ] || usage

command -v git >/dev/null || die 'git is not installed'
# A caller's GIT_DIR or GIT_INDEX_FILE would redirect every git call below.
# shellcheck disable=SC2046 # a list of variable names
unset $(git rev-parse --local-env-vars)
# A partial clone would otherwise fetch a missing object from its remote.
export GIT_NO_LAZY_FETCH=1

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
list=$here/export-release.list
source_root=$(git -C "$here" rev-parse --show-toplevel) || die 'the script is not in a git checkout'
commit=$(git -C "$source_root" rev-parse --verify --quiet "$commit_arg^{commit}") ||
  die "$commit_arg is not a commit of $source_root"

common_dir() { (cd "$1" && cd "$(git rev-parse --git-common-dir)" && pwd -P); }

[ -d "$public_arg" ] || die "$public_arg is not a directory"
public=$(cd "$public_arg" && pwd -P)
top=$(git -C "$public" rev-parse --show-toplevel 2>/dev/null) || die "$public_arg is not a git work tree"
{ [ -n "$top" ] && [ "$(cd "$top" && pwd -P)" = "$public" ]; } ||
  die "$public_arg is not the root of a git work tree"
[ "$(common_dir "$public")" != "$(common_dir "$source_root")" ] ||
  die "$public_arg is a work tree of the source repository itself"
dirty=$(git -C "$public" status --porcelain --untracked-files=all --ignore-submodules=none) ||
  die "cannot read the status of $public_arg"
if [ -n "$dirty" ]; then
  warn "$public_arg is not clean:"
  printf '%s\n' "$dirty" >&2
  exit 1
fi

# The list, checked whole before anything is written.
keeps=()
omits=()
[ -r "$list" ] || die "cannot read $list"
while IFS= read -r line || [ -n "$line" ]; do
  case $line in
    '' | '#'*) ;;
    *[[:space:]]) die "$list: trailing space or carriage return in: $line" ;;
    'keep '[!\ /]*) keeps+=("${line#keep }") ;;
    'omit '[!\ /]*) omits+=("${line#omit }") ;;
    *) die "$list: want \`keep <path>\` or \`omit <path>\`, got: $line" ;;
  esac
done <"$list"
{ [ "${#keeps[@]}" -gt 0 ] && [ "${#omits[@]}" -gt 0 ]; } || die "$list lists no keep or no omit paths"

# repo_of reads project.yaml on stdin and prints the value of its one repo:
# line as host[:port]/path, without scheme, user and .git, in lower case.
repo_of() {
  awk '
    /^repo:/ {
      n++
      v = $0
      sub(/^repo:[ \t]*/, "", v)
      sub(/[ \t\r]+$/, "", v)
      q = substr(v, 1, 1)
      if (q == "\"" || q == "\047") {
        v = substr(v, 2)
        end = index(v, q)
        if (!end) exit 1
        v = substr(v, 1, end - 1)
      } else {
        sub(/(^|[ \t]+)#.*$/, "", v)
      }
      sub(/^[A-Za-z][A-Za-z0-9+.-]*:\/\//, "", v)
      sub(/^[^\/@]*@/, "", v)
      sub(/\/+$/, "", v)
      sub(/\.git$/, "", v)
      repo = tolower(v)
    }
    END { if (n != 1) exit 1; print repo }'
}

project=.brigada/project.yaml
private_repo=$(git -C "$source_root" show "$commit:$project" 2>/dev/null | repo_of) ||
  die "cannot read the repo: line of $project in $commit_arg"
private_host=${private_repo%%[:/]*}
private_name=${private_repo##*[:/]}
{ [ -n "$private_host" ] && [ -n "$private_name" ] && [ "$private_host" != "$private_repo" ]; } ||
  die "the repo: line of $project in $commit_arg holds no host and repository name"

# A public repository without a first commit has an empty tree.
if public_head=$(git -C "$public" rev-parse --verify --quiet 'HEAD^{tree}'); then
  :
else
  public_head=$(git -C "$public" hash-object -t tree -w --stdin </dev/null)
fi
public_repo=
if git -C "$public" cat-file -e "$public_head:$project" 2>/dev/null; then
  public_repo=$(git -C "$public" show "$public_head:$project" | repo_of) ||
    die "cannot read the repo: line of $project in $public_arg"
  [ "$public_repo" != "$private_repo" ] ||
    die "$project names the same repository in $commit_arg and in $public_arg"
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/export-release.XXXXXX")
trap 'rm -rf "$work"' EXIT
work=$(cd "$work" && pwd -P)
mkdir "$work/objects"

# 1. The source commit's tree without the listed paths. It is built in an
# index and an object store of its own, so the source repository stays as it
# is and no object of a listed path reaches the public one.
source_objects=$(cd "$source_root" && cd "$(git rev-parse --git-path objects)" && pwd -P)
source_git() {
  GIT_INDEX_FILE=$work/source.index GIT_OBJECT_DIRECTORY=$work/objects \
    GIT_ALTERNATE_OBJECT_DIRECTORIES=$source_objects git -C "$source_root" "$@"
}
source_git read-tree "$commit"
for path in "${keeps[@]}" "${omits[@]}"; do
  source_git ls-files -z -- ":(top,literal)$path" >"$work/paths"
  source_git update-index -z --force-remove --stdin <"$work/paths"
done
for path in "${omits[@]}"; do
  if [ -n "$(git -C "$source_root" ls-tree --full-tree "$commit" -- "$path")" ]; then
    say "left out: $path"
  else
    say "left out: $path (the source commit has no such path; is the list out of date?)"
  fi
done
# Not a pipe: grep -q stops at its first match, and pipefail would then take
# the status of the interrupted git for "no submodule".
source_git ls-files -s >"$work/paths"
if grep -q '^160000 ' "$work/paths"; then
  die 'the source commit holds a submodule, whose files cannot be scanned'
fi
source_tree=$(source_git write-tree)
printf '%s\n' "$source_tree" | source_git pack-objects --revs --stdout -q >"$work/pack"
git -C "$public" unpack-objects -q <"$work/pack"

# 2. The kept paths, from the public checkout's own commit.
public_git() { GIT_INDEX_FILE=$work/public.index git -C "$public" "$@"; }
public_git read-tree "$source_tree"
for path in "${keeps[@]}"; do
  git -C "$public" ls-tree -r -z --full-tree "$public_head" -- "$path" >"$work/entries"
  if [ -s "$work/entries" ]; then
    public_git update-index -z --index-info <"$work/entries"
    say "kept the public version: $path"
  else
    say "not exported: $path (the public side has none, and the source's is not taken)"
  fi
done
tree=$(public_git write-tree)

# 3. The public checkout. A two-tree merge also deletes what the release
# drops. It would silently overwrite or remove an ignored file, so look for
# one first: where the export puts a file, above it and below it.
ignored_in_the_way() {
  local rest=$1 path='' below
  while :; do
    path=$path${rest%%/*}
    if [ -L "$public/$path" ] || { [ -e "$public/$path" ] && [ ! -d "$public/$path" ]; }; then
      # A tracked file gives way to a directory; the merge sees to that.
      if git -C "$public" ls-files --error-unmatch -- ":(literal)$path" >/dev/null 2>&1; then
        return 1
      fi
      return 0
    fi
    [ -d "$public/$path" ] || return 1
    case $rest in */*) rest=${rest#*/} path=$path/ ;; *) break ;; esac
  done
  # A directory where the export puts a file.
  below=$(git -C "$public" ls-files --others -- ":(literal)$path/") ||
    die "cannot list the files of $public_arg"
  [ -n "$below" ]
}
git -C "$public" diff-tree -r -z --no-renames --diff-filter=A --name-only \
  "$public_head" "$tree" >"$work/added"
while IFS= read -r -d '' path; do
  if ignored_in_the_way "$path"; then
    die "$public_arg has an ignored file where the export puts one: $path"
  fi
done <"$work/added"
git -C "$public" read-tree -m -u "$public_head" "$tree" ||
  die "cannot update the files of $public_arg"

leave_note() {
  warn "the export is left staged in $public for inspection; \`git reset --hard\` there undoes it"
}
# checkout_is_export fails unless index and files are the scanned tree. An
# ignored file can turn up here: the release's .gitignore may not cover it.
checkout_is_export() {
  local others
  [ "$(git -C "$public" write-tree)" = "$tree" ] || return 1
  git -C "$public" update-index -q --refresh || return 1
  git -C "$public" diff-files --quiet || return 1
  others=$(git -C "$public" ls-files --others --exclude-standard) || return 1
  [ -z "$others" ]
}
not_export() {
  warn "$1:"
  git -C "$public" status --short --untracked-files=all | grep -v '^[AMDRT]  ' >&2 || true
  leave_note
  exit 1
}
checkout_is_export || not_export "$public_arg holds changes or files that are not part of the export"
say "$public now holds the files of $commit"

# 4. The scans read a copy written from the tree itself. It sits one level
# down, in tree/, so that no exception file in it (.guard-allow,
# .gitleaksignore) is at the root, where the scanners would obey it. A
# symbolic link becomes a file holding its target.
scan=$work/scan
mkdir "$scan"
(
  cd "$public"
  GIT_INDEX_FILE=$work/public.index git -c core.symlinks=false -c core.autocrlf=false \
    checkout-index -a --prefix="$scan/tree/"
)
want=$(git -C "$public" ls-tree -r -z --name-only "$tree" | tr -cd '\0' | wc -c)
have=$(find "$scan/tree" -type f -print0 | tr -cd '\0' | wc -c)
{ [ "$want" -eq "$have" ] && [ "$want" -gt 0 ]; } ||
  die "the scan copy holds $((have)) files, the export $((want))"
say "scanning $((want)) files"

failed=false
scan_failed() {
  warn "$@"
  failed=true
}
strip_tree() { sed -e 's|^\./||' -e 's|^tree/|  |'; }

# The rules are the source commit's own gitleaks config without any of its
# allowlist tables, so there is no second copy of them to keep.
gitleaks_config() {
  git -C "$source_root" show "$commit:.github/gitleaks.toml" | awk '
    /^[ \t]*#/ { next }
    /^[ \t]*\[/ { skip = ($0 ~ /^[ \t]*\[+[ \t]*(rules[ \t]*\.[ \t]*)?allowlists?[ \t]*\]/) }
    !skip { print }' >"$work/gitleaks.toml" || return 1
  grep -Eq '^[[:space:]]*useDefault[[:space:]]*=[[:space:]]*true' "$work/gitleaks.toml" || return 1
  grep -Eq '^id = "private-ipv4"$' "$work/gitleaks.toml" || return 1
  ! grep -Eiq 'allowlist|disabledRules' "$work/gitleaks.toml"
}
scan_gitleaks() {
  local status=0
  if ! command -v gitleaks >/dev/null; then
    scan_failed 'gitleaks: not installed, so the export was not scanned with it'
    return
  fi
  if ! gitleaks_config; then
    scan_failed 'gitleaks: cannot take the rules from .github/gitleaks.toml of the source commit'
    return
  fi
  printf '%s' '{{range .}}{{.File}}:{{.StartLine}}: {{.RuleID}}{{"\n"}}{{end}}' >"$work/gitleaks.tmpl"
  # Exit code 1 is also gitleaks' own failure, so a leak gets another one.
  (
    cd "$scan"
    gitleaks dir --config "$work/gitleaks.toml" --ignore-gitleaks-allow --redact --no-banner \
      --no-color --log-level info --exit-code 42 --report-format template \
      --report-template "$work/gitleaks.tmpl" --report-path "$work/gitleaks.out" .
  ) >"$work/gitleaks.log" 2>&1 || status=$?
  if [ "$status" -eq 42 ] && [ -s "$work/gitleaks.out" ]; then
    scan_failed 'gitleaks: findings:'
    strip_tree <"$work/gitleaks.out" >&2
    return
  fi
  # gitleaks can exit 0 after an error or a skipped file, which it only logs.
  if [ "$status" -ne 0 ] || [ ! -f "$work/gitleaks.out" ] || [ -s "$work/gitleaks.out" ] ||
    grep -Eq '(^|[[:space:]])(WRN|ERR|FTL)([[:space:]]|$)' "$work/gitleaks.log"; then
    scan_failed "gitleaks: the scan did not complete (exit $status):"
    cat "$work/gitleaks.log" >&2
    return
  fi
  say 'gitleaks: clean'
}

# scan_term searches contents and file names for one fixed string, in any
# case. The hit is named by its label.
scan_term() {
  local label=$1 term=$2 status=0 path rest
  (cd "$scan" && LC_ALL=C grep -rnaoiF --null -e "$term" tree) >"$work/hits" || status=$?
  if [ "$status" -gt 1 ]; then
    scan_failed "private references: the search for the $label failed (grep exit $status)"
    return
  fi
  while IFS= read -r -d '' path && IFS= read -r rest; do
    printf '%s:%s: %s\n' "${path#tree/}" "${rest%%:*}" "$label" >>"$work/private"
  done <"$work/hits"
  status=0
  git -C "$public" -c core.quotePath=false ls-tree -r --name-only "$tree" >"$work/names" || status=2
  LC_ALL=C grep -aiF -e "$term" "$work/names" >"$work/hits" || status=$((status + $?))
  if [ "$status" -gt 1 ]; then
    scan_failed "private references: the search of file names for the $label failed"
    return
  fi
  while IFS= read -r path; do
    printf '%s: %s in the file name\n' "$path" "$label" >>"$work/private"
  done <"$work/hits"
}
scan_private() {
  local public_host=${public_repo%%[:/]*} before=$failed label term
  : >"$work/private"
  set -- "private repository name" "$private_name"
  # On a host both repositories share, only the name tells them apart.
  if [ "$private_host" != "$public_host" ]; then
    set -- "$@" "private repository address" "$private_host"
  fi
  while [ "$#" -gt 0 ]; do
    label=$1 term=$2
    shift 2
    scan_term "$label" "$term"
    # The same string as a regular expression quotes it.
    case $term in *.*) scan_term "$label" "${term//./\\.}" ;; esac
  done
  if [ -s "$work/private" ]; then
    scan_failed 'private references: findings:'
    sort -u "$work/private" | sort -s -t : -k 1,1 -k 2,2n | sed 's|^|  |' >&2
  elif [ "$failed" = "$before" ]; then
    say 'private references: clean'
  fi
}

# guard is built from the export. It reads its allowlist at the root of the
# git repository it runs in and scans the files tracked there, so the copy
# becomes a repository with an empty one.
scan_guard() {
  local status=0
  if ! command -v go >/dev/null; then
    scan_failed 'guard: go is not installed, so the export was not scanned with it'
    return
  fi
  if ! (cd "$scan/tree" && GOWORK=off go build -buildvcs=false -o "$work/guard" ./internal/tools/guard) >&2; then
    scan_failed 'guard: cannot build it from the export'
    return
  fi
  : >"$scan/.guard-allow"
  if ! git init -q "$scan" >&2 ||
    ! git -C "$scan" -c core.autocrlf=false -c core.safecrlf=false add -A -f . >&2; then
    scan_failed 'guard: cannot prepare the scan copy'
    return
  fi
  (cd "$scan" && "$work/guard") >"$work/guard.out" 2>"$work/guard.err" || status=$?
  if [ "$status" -eq 0 ] && [ ! -s "$work/guard.out" ]; then
    say 'guard: clean'
  elif [ -s "$work/guard.out" ]; then
    scan_failed 'guard: findings:'
    strip_tree <"$work/guard.out" >&2
  else
    scan_failed "guard: the scan did not complete (exit $status):"
    cat "$work/guard.err" >&2
  fi
}

# Every scan runs, so one run shows all there is to fix. guard comes last,
# since it adds a .git directory to the copy.
scan_gitleaks
scan_private
scan_guard
if [ "$failed" = true ]; then
  leave_note
  die 'FAILED: the export did not pass the scans; the checks were not run'
fi

if [ "$scan_only" = true ]; then
  say "the scans passed. The checks were NOT run (--scan-only), so this export is not ready to publish"
  exit 0
fi

# 5. The checks: the first indented block of AGENTS.md's Checks section, one
# command per line. A later block there is not a check.
git -C "$public" show "$tree:AGENTS.md" | awk '
  /^## / { on = ($0 == "## Checks"); next }
  !on || done { next }
  /^    / { seen = 1; print substr($0, 5); next }
  seen { done = 1 }' >"$work/checks" || die 'cannot read AGENTS.md of the export'
[ -s "$work/checks" ] || die 'AGENTS.md of the export has no commands in its Checks section'
# The gofmt check passes on empty output, so a missing gofmt would pass it.
command -v gofmt >/dev/null || die 'gofmt is not installed, so the checks cannot run'
while IFS= read -r check <&3; do
  say "check: $check"
  if ! (cd "$public" && bash -c "$check") 3<&-; then
    leave_note
    die "FAILED: check: $check"
  fi
done 3<"$work/checks"
checkout_is_export || not_export 'the checks changed the public checkout, which no longer holds what was scanned'

say "the scans and the checks passed. The release is staged in $public; review and commit it there"
