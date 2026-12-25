#!/bin/bash
# Creates the bucket in WALG_S3_PREFIX when it is missing: wal-g does not
# create one itself (confirmed live). Used by docker-entrypoint-walg.sh and by
# basebackup-loop.sh, which start together in a k8s pod, so neither can rely on
# the other having done it. Idempotent, cheap, safe to repeat.
#
# The storage is rclone's remote "walg:", set up from the variables wal-g
# itself reads (AWS_ENDPOINT, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY,
# AWS_REGION): no config file, and no key on a command line.

set -euo pipefail

bucket="$(echo "$WALG_S3_PREFIX" | sed -E 's#^s3://([^/]+).*#\1#')"

export RCLONE_CONFIG=/dev/null
export RCLONE_CONFIG_WALG_TYPE=s3
export RCLONE_CONFIG_WALG_PROVIDER=Other
export RCLONE_CONFIG_WALG_ENV_AUTH=false
export RCLONE_CONFIG_WALG_ENDPOINT="$AWS_ENDPOINT"
export RCLONE_CONFIG_WALG_ACCESS_KEY_ID="$AWS_ACCESS_KEY_ID"
export RCLONE_CONFIG_WALG_SECRET_ACCESS_KEY="$AWS_SECRET_ACCESS_KEY"
# The region requests are signed with. A new bucket is made without a location
# constraint, as mc made it.
export RCLONE_CONFIG_WALG_REGION="${AWS_REGION:-}"

# Look before creating. A provider whose region differs from the one asked for
# can refuse a CreateBucket on the location constraint before it gets as far as
# "already exists"; against such a provider postgres once failed to start
# although the bucket was there.
if ! rclone lsf --max-depth 1 "walg:${bucket}" >/dev/null 2>&1; then
  rclone mkdir "walg:${bucket}"
fi
