#!/bin/sh
# Starts Versity S3 Gateway on :9000 over /data. The root user's key is in
# ROOT_ACCESS_KEY and ROOT_SECRET_KEY (versitygw reads them itself).
#
#   /data/buckets   the objects: /data/buckets/<bucket>/<key>, plain files
#   /data/meta      their metadata, beside rather than in extended attributes,
#                   which not every volume has
#
# --fsync: an upload is answered only once it is on disk; a dump is written
#   once a night, and must survive the server stopping straight after.
# --allow-any-region: a client that signs for another region than us-east-1
#   (WAL-G with AWS_REGION, rclone with BACKUP_REGION) is accepted, as MinIO
#   accepted it.
# --quiet: no line per request; errors are still logged.
set -eu
mkdir -p /data/buckets /data/meta
exec versitygw --port :9000 --health /health --quiet --allow-any-region \
  posix --fsync --sidecar /data/meta /data/buckets
