#!/usr/bin/env bash
set -euo pipefail

# Without explicit paths, check every tracked file in the working tree.
if [[ $# -eq 0 ]]; then
  cd -- "$(git rev-parse --show-toplevel)"
  git ls-files -z | xargs -0 -r bash ./check_unicode_hygiene.sh
  exit 0
fi

# Allow ordinary spaces, tabs and line endings; reject other separators,
# controls, format characters and default-ignorable Unicode code points.
invisible='[\p{Cc}\p{Cf}\p{Z}\p{Default_Ignorable_Code_Point}&&[^\t\r\n ]]'
status=0
for path in "$@"; do
  # Tracked files deleted from the working tree have no contents to check.
  [[ -e "$path" || -L "$path" ]] || continue
  if ! iconv -f UTF-8 -t UTF-8 -- "$path" > /dev/null; then
    printf '%s: cannot read as valid UTF-8\n' "$path" >&2
    status=1
    continue
  fi
  if rg --text --with-filename --count -- "$invisible" "$path"; then
    printf '%s: invisible characters found (matching line count above)\n' "$path" >&2
    status=1
  else
    result=$?
    if [[ $result -ne 1 ]]; then
      exit "$result"
    fi
  fi
done
exit "$status"
