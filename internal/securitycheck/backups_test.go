package securitycheck

import (
	"strings"
	"testing"
	"time"
)

func TestBackups(t *testing.T) {
	yes, no := true, false
	run := func(hoursAgo int, ok bool) *BackupRun {
		return &BackupRun{At: now.Add(-time.Duration(hoursAgo) * time.Hour), OK: ok, Dumps: 12, Bytes: 45_300_000,
			Encrypted: &yes, Target: "s3.eu-west-3.amazonaws.com", Alerts: true, Detail: "12 dump(s) uploaded"}
	}
	tested := &BackupRun{At: now.Add(-10 * 24 * time.Hour), OK: true, Encrypted: &yes, Detail: "run 20261218T030000Z: 12 dump(s) opened with the private key and read through"}
	want(t, BackupsCheck(now, Backups{LastOK: run(9, true), KeyTestOK: tested}), Passed, "12 dumps, 45 MB, encrypted, to s3.eu-west-3.amazonaws.com")
	want(t, BackupsCheck(now, Backups{}), Attention, "No backup has reported", "backup-schedule.sh now")
	want(t, BackupsCheck(now, Backups{LastOK: run(30, true)}), Attention, "Last night's backup has not reported")
	want(t, BackupsCheck(now, Backups{LastOK: run(60, true)}), Failed, "more than two days")
	failed := run(2, false)
	failed.Detail = "stopped (exit 1) at: uploading backup-mavericks.dump.age"
	want(t, BackupsCheck(now, Backups{LastOK: run(26, true), LastFailed: failed}), Failed, "last backup failed", "uploading backup-mavericks.dump.age")
	// A failure the next run made good is history.
	want(t, BackupsCheck(now, Backups{LastOK: run(2, true), LastFailed: run(26, false), KeyTestOK: tested}), Passed)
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
	want(t, BackupsCheck(now, Backups{LastOK: run(2, true), WatchOK: run(1, true), KeyTestOK: tested}), Passed, "arrived and reads through")

	archived, failing := now.Add(-3*time.Hour), now.Add(-time.Hour)
	want(t, BackupsCheck(now, Backups{LastOK: run(9, true), ArchivedAt: &archived, ArchiveFailedAt: &failing}), Failed, "continuous archive", "failing since")
	want(t, BackupsCheck(now, Backups{LastOK: run(9, true), ArchivedAt: &failing, ArchiveFailedAt: &archived, KeyTestOK: tested}), Passed, "last segment archived")
}

// The tests with the private keys (2026-12-28): encrypted dumps nobody opened
// with their key ask for a test, every 90 days; a failed test fails the row;
// the continuous archive's is shown, and asked for beside the dumps'.
func TestBackupKeyTests(t *testing.T) {
	yes, no := true, false
	backup := &BackupRun{At: now.Add(-9 * time.Hour), OK: true, Dumps: 12, Bytes: 45_300_000, Encrypted: &yes, Target: "s3.example.com", Alerts: true}
	test := func(daysAgo int, ok bool, encrypted *bool, detail string) *BackupRun {
		return &BackupRun{At: now.Add(-time.Duration(daysAgo) * 24 * time.Hour), OK: ok, Encrypted: encrypted, Detail: detail}
	}
	opened := test(10, true, &yes, "run 20261218T030000Z: 12 dump(s) opened with the private key and read through")
	archived := now.Add(-time.Hour)

	want(t, BackupsCheck(now, Backups{LastOK: backup}), Attention, "Nothing has shown that the backups open with their private key", "./setup.sh backup-test")
	want(t, BackupsCheck(now, Backups{LastOK: backup, KeyTestOK: opened}), Passed, "Last key test", "opened with the private key")
	want(t, BackupsCheck(now, Backups{LastOK: backup, KeyTestOK: test(91, true, &yes, "run x: 12 dump(s) opened")}), Attention, "more than 90 days")
	want(t, BackupsCheck(now, Backups{LastOK: backup, KeyTestOK: test(3, true, &no, "run x: 12 dump(s) read through (not encrypted)")}), Attention, "from before they were encrypted")
	wrong := test(1, false, &yes, "backup-mavericks-20261227T030000Z.dump.age did not open with the key given")
	want(t, BackupsCheck(now, Backups{LastOK: backup, KeyTestOK: opened, KeyTestFailed: wrong}), Failed, "may not be restorable", "did not open with the key given", "backup-key --replace")
	// A test that worked after the failed one is the word that counts.
	want(t, BackupsCheck(now, Backups{LastOK: backup, KeyTestOK: test(0, true, &yes, "run y: opened"), KeyTestFailed: wrong}), Passed)
	// Not encrypted: there is no key to lose; the row asks for encryption instead.
	plain := *backup
	plain.Encrypted = &no
	c := BackupsCheck(now, Backups{LastOK: &plain})
	want(t, c, Attention, "not encrypted")
	if strings.Contains(c.Found, "private key") {
		t.Errorf("unencrypted backups ask for a key test: %s", c.Found)
	}
	// The continuous archive: shown, a failure fails the row, and the fix asks for its test.
	want(t, BackupsCheck(now, Backups{LastOK: backup, ArchivedAt: &archived}), Attention, "walg-test.sh")
	want(t, BackupsCheck(now, Backups{LastOK: backup, KeyTestOK: opened, ArchivedAt: &archived,
		ArchiveTestOK: test(5, true, &yes, "base_0000000100000000000000A2: its first WAL segment opened with the private key")}), Passed, "Last test of the continuous archive")
	want(t, BackupsCheck(now, Backups{LastOK: backup, KeyTestOK: opened, ArchivedAt: &archived,
		ArchiveTestFailed: test(1, false, &yes, "base_x's first WAL segment did not open with the key given")}), Failed, "continuous archive (WAL-G) failed", "did not open")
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
