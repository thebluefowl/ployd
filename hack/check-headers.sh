#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Every source file carries an SPDX license header: AGPL-3.0-only, except
# under packages/ (the @ployd/* npm packages), which are MIT.
set -euo pipefail
cd "$(dirname "$0")/.."

bad=0
while IFS= read -r f; do
  case $f in
    packages/*) want="SPDX-License-Identifier: MIT" ;;
    *) want="SPDX-License-Identifier: AGPL-3.0-only" ;;
  esac
  if ! head -n 5 "$f" | grep -q "$want"; then
    echo "missing '$want': $f"
    bad=1
  fi
done < <(git ls-files --cached --others --exclude-standard \
  '*.go' '*.rs' '*.ts' '*.tsx' '*.mjs' '*.sh' '*.Dockerfile' \
  | grep -v -e '^vendor/' -e '/node_modules/' -e '/dist/' -e 'zz_generated')

if [[ $bad == 1 ]]; then
  echo "Add the SPDX header (see an existing file for the exact lines)." >&2
  exit 1
fi
echo "license headers ok"
