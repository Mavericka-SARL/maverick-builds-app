package securitycheck

import (
	"testing"
	"time"
)

func TestBackups(t *testing.T) {
	yes, no := true, false
	run := func(hoursAgo int, ok bool) *BackupRun {
		return &BackupRun{At: now.Add(-time.Duration(hoursAgo) * time.Hour), OK: ok, Dumps: 12, Bytes: 45_300_000,
			Encrypted: &yes, Target: "s3.eu-west-3.amazonaws.com", Alerts: true, Detail: "12 dump(s) uploaded"}
	}
	want(t, BackupsCheck(now, Backups{LastOK: run(9, true)}), Passed, "12 dumps, 45 MB, encrypted, to s3.eu-west-3.amazonaws.com")
	want(t, BackupsCheck(now, Backups{}), Attention, "No backup has reported", "backup-schedule.sh now")
	want(t, BackupsCheck(now, Backups{LastOK: run(30, true)}), Attention, "Last night's backup has not reported")
	want(t, BackupsCheck(now, Backups{LastOK: run(60, true)}), Failed, "more than two days")
	failed := run(2, false)
	failed.Detail = "stopped (exit 1) at: uploading backup-mavericks.dump.age"
	want(t, BackupsCheck(now, Backups{LastOK: run(26, true), LastFailed: failed}), Failed, "last backup failed", "uploading backup-mavericks.dump.age")
	// A failure the next run made good is history.
	want(t, BackupsCheck(now, Backups{LastOK: run(2, true), LastFailed: run(26, false)}), Passed)
	want(t, BackupsCheck(now, Backups{LastFailed: failed}), Failed, "No backup has worked yet")

	plain := run(9, true)
	plain.Encrypted = &no
	want(t, BackupsCheck(now, Backups{LastOK: plain}), Attention, "not encrypted", "./setup.sh backup-key")
	local := run(9, true)
	local.Target = "storage"
	want(t, BackupsCheck(now, Backups{LastOK: local}), Attention, "stay on this server")
	quiet := run(9, true)
	quiet.Alerts = false
	want(t, BackupsCheck(now, Backups{LastOK: quiet}), Attention, "Nobody is told", "ALERT_EMAIL")
	// Several at once: all named, the worst wins.
	both := run(60, true)
	both.Encrypted, both.Target = &no, "minio"
	c := BackupsCheck(now, Backups{LastOK: both})
	want(t, c, Failed, "more than two days", "not encrypted", "stay on this server")

	watch := run(1, false)
	watch.Detail, watch.Encrypted = "ALERT: no mavericks backup within 2 hours", nil
	want(t, BackupsCheck(now, Backups{LastOK: run(2, true), WatchFailed: watch}), Failed, "missing or unreadable", "no mavericks backup")
	want(t, BackupsCheck(now, Backups{LastOK: run(2, true), WatchOK: run(1, true)}), Passed, "arrived and reads through")

	archived, failing := now.Add(-3*time.Hour), now.Add(-time.Hour)
	want(t, BackupsCheck(now, Backups{LastOK: run(9, true), ArchivedAt: &archived, ArchiveFailedAt: &failing}), Failed, "continuous archive", "failing since")
	want(t, BackupsCheck(now, Backups{LastOK: run(9, true), ArchivedAt: &failing, ArchiveFailedAt: &archived}), Passed, "last segment archived")
}

func TestSameServer(t *testing.T) {
	for host, same := range map[string]bool{
		"storage": true, "minio": true, "": true, "localhost": true, "127.0.0.1": true,
		"storage.mavericks.svc": true, "storage.mavericks.svc.cluster.local": true,
		"storage.example.com": false, "s3.eu-west-3.amazonaws.com": false, "192.168.1.20": false,
	} {
		if SameServer(host) != same {
			t.Errorf("SameServer(%q) = %v", host, !same)
		}
	}
}

func TestRestoreTest(t *testing.T) {
	want(t, RestoreTest(nil, now), Confirm, "Nobody has confirmed")
	c := RestoreTest(&Confirmation{By: "Anna Berg", On: "2026-10-01", Expires: now.AddDate(0, 0, 100)}, now)
	want(t, c, Passed, "Anna Berg")
	if c.ConfirmDays != 180 {
		t.Errorf("confirm days %d", c.ConfirmDays)
	}
}
