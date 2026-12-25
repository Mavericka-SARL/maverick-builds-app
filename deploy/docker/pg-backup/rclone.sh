#!/bin/sh
# rclone, with the backup storage as its remote "backup:", set up from this
# container's own settings: MINIO_URL, MINIO_ROOT_USER, MINIO_ROOT_PASSWORD and
# BACKUP_REGION. So every script here, and any command an operator runs in the
# container, reaches the same storage the same way:
#
#   rclone lsf "backup:$BACKUP_BUCKET/pg/"
#
# Nothing is written to a config file, and the key is never on a command line,
# where any process on the machine could read it. The real binary is
# /usr/local/libexec/rclone.

: "${RCLONE_CONFIG:=/dev/null}"
export RCLONE_CONFIG
export RCLONE_CONFIG_BACKUP_TYPE=s3
export RCLONE_CONFIG_BACKUP_PROVIDER=Other
export RCLONE_CONFIG_BACKUP_ENV_AUTH=false
export RCLONE_CONFIG_BACKUP_ENDPOINT="${MINIO_URL:-}"
export RCLONE_CONFIG_BACKUP_ACCESS_KEY_ID="${MINIO_ROOT_USER:-}"
export RCLONE_CONFIG_BACKUP_SECRET_ACCESS_KEY="${MINIO_ROOT_PASSWORD:-}"
# Requests are signed for the bucket's region. mc asked the storage for it;
# rclone uses the one it is given, and us-east-1 without one. So with
# BACKUP_REGION empty the storage is asked here, as mc asked: AWS and Versity
# name a bucket's region even to a request without credentials. MinIO does
# not, and takes us-east-1. A new bucket is made in BACKUP_REGION alone.
region="${BACKUP_REGION:-}"
if [ -z "$region" ] && [ -n "${MINIO_URL:-}" ] && [ -n "${BACKUP_BUCKET:-}" ]; then
  region="$(curl -sI --max-time 10 "${MINIO_URL%/}/${BACKUP_BUCKET}" 2>/dev/null | tr -d '\r' \
    | awk 'tolower($1) == "x-amz-bucket-region:" { print $2; exit }')"
fi
export RCLONE_CONFIG_BACKUP_REGION="$region"
export RCLONE_CONFIG_BACKUP_LOCATION_CONSTRAINT="${BACKUP_REGION:-}"
# An object's age is the time it was stored, as it was with mc. rclone would
# otherwise read the file time it records on upload, one request per object.
: "${RCLONE_USE_SERVER_MODTIME:=true}"
export RCLONE_USE_SERVER_MODTIME

exec /usr/local/libexec/rclone "$@"
