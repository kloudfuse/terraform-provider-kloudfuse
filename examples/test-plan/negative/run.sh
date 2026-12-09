#!/usr/bin/env bash
# Runs the negative cases (N1, N2, N4 and N6; N3 and N5 aren't automated here)
# and, when KLOUDFUSE_GATED_URL is set, the capability gating cases (G1 to G4)
# against an install with those features off.
#
#   ./run.sh               every case
#   ./run.sh n2 g1         only cases whose name starts with n2 or g1
#
# Each case is a directory under cases/ holding main.tf and an expect file:
# line 1 is the kind, line 2 a pattern the error must contain (empty: any
# error, printed for you to judge).
#   plan    terraform plan must fail.
#   apply   terraform apply must fail; destroy then runs and must leave no
#           resource behind.
#   gated   terraform plan must fail, run with KLOUDFUSE_URL and
#           KLOUDFUSE_TOKEN set to KLOUDFUSE_GATED_URL and KLOUDFUSE_GATED_TOKEN.
#
# Uses KLOUDFUSE_URL, KLOUDFUSE_TOKEN and TF_CLI_CONFIG_FILE as you have them.
# Cases run in copies under a temporary directory, so this directory stays clean;
# it is removed at the end unless a cleanup failed.

set -u
here="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/kf-test-plan-negative.XXXXXX")"
# Kept when a destroy failed or left something behind: its state is the way to
# clean up.
keep_work=""
cleanup_work() {
  if [ -n "$keep_work" ]; then
    printf 'State kept for cleanup: %s (run terraform destroy in the case directory)\n' "$work"
  else
    rm -rf "$work"
  fi
}
trap cleanup_work EXIT

dev_overrides=""
if [ -n "${TF_CLI_CONFIG_FILE:-}" ] && grep -q dev_overrides "$TF_CLI_CONFIG_FILE" 2>/dev/null; then
  dev_overrides=yes
fi

pass=0
fail=0
skip=0
failed=""

selected() {
  local name="$1"
  shift
  [ $# -eq 0 ] && return 0
  for f in "$@"; do
    case "$name" in "$f"*) return 0 ;; esac
  done
  return 1
}

report() {
  local name="$1" ok="$2" why="$3"
  if [ "$ok" = yes ]; then
    pass=$((pass + 1))
    printf 'PASS  %s\n' "$name"
  else
    fail=$((fail + 1))
    failed="$failed $name"
    printf 'FAIL  %s: %s\n' "$name" "$why"
  fi
}

for dir in "$here"/cases/*/; do
  name="$(basename "$dir")"
  selected "$name" ${@+"$@"} || continue

  kind="$(sed -n 1p "$dir/expect")"
  pattern="$(sed -n 2p "$dir/expect")"

  if [ "$kind" = gated ] && [ -z "${KLOUDFUSE_GATED_URL:-}" ]; then
    skip=$((skip + 1))
    printf 'SKIP  %s: set KLOUDFUSE_GATED_URL to run it\n' "$name"
    continue
  fi

  case_dir="$work/$name"
  cp -R "$dir" "$case_dir"
  log="$case_dir/out.log"

  (
    cd "$case_dir" || exit 2
    if [ "$kind" = gated ]; then
      export KLOUDFUSE_URL="$KLOUDFUSE_GATED_URL"
      export KLOUDFUSE_TOKEN="${KLOUDFUSE_GATED_TOKEN:-${KLOUDFUSE_TOKEN:-}}"
    fi
    # With dev_overrides, init isn't needed (and fails for an unpublished provider).
    if [ -z "$dev_overrides" ]; then
      terraform init -input=false -no-color >init.log 2>&1 || { cat init.log; exit 3; }
    fi
    case "$kind" in
      apply) terraform apply -input=false -no-color -auto-approve ;;
      *) terraform plan -input=false -no-color ;;
    esac
  ) >"$log" 2>&1
  status=$?

  if [ $status -eq 3 ]; then
    report "$name" no "terraform init failed: $(tail -3 "$log" | tr '\n' ' ')"
    continue
  fi

  # Terraform wraps long error lines; match against the output on one line.
  flat="$(tr -s ' \n\t' '   ' <"$log")"
  ok=yes
  why=""
  if [ $status -eq 0 ]; then
    ok=no
    why="succeeded, expected an error"
  elif [ -n "$pattern" ] && ! printf '%s' "$flat" | grep -qF -- "$pattern"; then
    ok=no
    why="error doesn't mention: $pattern"
  fi

  # An apply case passes only if destroy then leaves nothing behind.
  cleanup=""
  if [ "$kind" = apply ]; then
    left="$(
      cd "$case_dir" &&
        terraform destroy -input=false -no-color -auto-approve >destroy.log 2>&1 &&
        terraform state list 2>/dev/null
    )"
    if [ $? -ne 0 ]; then
      ok=no
      why="${why:+$why; }destroy failed"
      keep_work=yes
      cleanup="$case_dir/destroy.log"
    elif [ -n "$left" ]; then
      ok=no
      why="${why:+$why; }left in state after destroy: $(printf '%s' "$left" | tr '\n' ' ')"
      keep_work=yes
    fi
  fi

  report "$name" "$ok" "$why"
  if [ "$ok" = no ] && [ $status -ne 0 ]; then
    sed 's/^/      /' "$log" | grep -v '^      $' | tail -15
  fi
  if [ -n "$cleanup" ]; then
    tail -10 "$cleanup" | sed 's/^/      /'
  fi
  if [ "$ok" = yes ] && [ -z "$pattern" ]; then
    printf '      error, for you to judge:\n'
    grep -A4 '^Error:' "$log" | sed 's/^/      /' | head -12
  fi
done

printf '\n%d passed, %d failed, %d skipped\n' "$pass" "$fail" "$skip"
[ $fail -eq 0 ] || {
  printf 'Failed:%s\n' "$failed"
  exit 1
}
