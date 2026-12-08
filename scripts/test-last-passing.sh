#!/usr/bin/env bash
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin" "$tmp/archive"
printf '%s\n' 0123456789012345678901234567890123456789 > "$tmp/archive/checkout-sha"
python3 - "$tmp" <<'PY'
import sys
import zipfile
from pathlib import Path
root = Path(sys.argv[1])
with zipfile.ZipFile(root / "artifact.zip", "w") as archive:
    archive.write(root / "archive/checkout-sha", "checkout-sha")
PY
cat > "$tmp/bin/gh" <<'EOF'
#!/usr/bin/env bash
case "$2" in
  */actions/runs/99) echo 123 ;;
  */actions/workflows/123/runs\?event=pull_request\&status=success\&per_page=100)
    [ "${NO_RUNS:-}" = 1 ] || printf '98\n97\n' ;;
  */actions/runs/98/artifacts*)
    [[ "$4" == *'"gotia-pr-123-test-0"'* ]] || exit 1
    echo '' ;;
  */actions/runs/97/artifacts*)
    [[ "$4" == *'"gotia-pr-123-test-0"'* ]] || exit 1
    echo 42 ;;
  */actions/artifacts/42/zip) cat "$TEST_ARTIFACT" ;;
  *) echo "unexpected gh call: $*" >&2; exit 1 ;;
esac
EOF
chmod +x "$tmp/bin/gh"
export PATH="$tmp/bin:$PATH" TEST_ARTIFACT="$tmp/artifact.zip"
export GITHUB_REPOSITORY=owner/repo GITHUB_RUN_ID=99 RUNNER_TEMP="$tmp"
actual=$(bash "$root/scripts/last-passing.sh" gotia-pr-123-test-0)
expected=0123456789012345678901234567890123456789
if [ "$actual" != "$expected" ]; then
  echo "expected the successful run's recorded checkout $expected, got $actual" >&2
  exit 1
fi
actual=$(NO_RUNS=1 bash "$root/scripts/last-passing.sh" gotia-pr-123-test-0)
if [ -n "$actual" ]; then
  echo "expected no baseline without a successful run, got $actual" >&2
  exit 1
fi
