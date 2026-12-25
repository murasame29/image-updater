#!/usr/bin/env bash
# Reproducible chart package: same source and SOURCE_DATE_EPOCH give the same bytes.
set -euo pipefail

chart_dir="${1:?usage: package_chart.sh <chart-directory> <destination>}"
dest="${2:?usage: package_chart.sh <chart-directory> <destination>}"
epoch="${SOURCE_DATE_EPOCH:-$(git log -1 --format=%ct)}"

work="$(mktemp -d)"
archive="$(helm package "${chart_dir}" --destination "${work}" | awk '{print $NF}')"
mkdir "${work}/x"
tar --extract --touch --no-same-owner --file "${archive}" -C "${work}/x"
mkdir -p "${dest}"
tar --create --sort=name --mtime="@${epoch}" --owner=0 --group=0 --numeric-owner \
  --format=gnu --mode=u=rwX,go=rX -C "${work}/x" image-updater \
  | gzip -n -9 > "${dest}/$(basename "${archive}")"
