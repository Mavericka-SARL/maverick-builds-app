package securitycheck

import (
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	// BackupLate is when a nightly backup is a night behind, BackupMissing
	// when it has missed two and the check fails.
	BackupLate    = 26 * time.Hour
	BackupMissing = 50 * time.Hour
	// RestoreConfirmDays is how long a person's word that a restore was
	// tried counts.
	RestoreConfirmDays = 180
)

// BackupRun is what one run of the backup job, or of its watchdog, reported
// (platform.backup_report).
type BackupRun struct {
	At        time.Time
	OK        bool
	Detail    string
	Dumps     int
	Bytes     int64
	Encrypted *bool // nil: the watchdog, which does not say
	Target    string
	Alerts    bool // ALERT_EMAIL was set
}

// Backups is what the installation knows about its backups: the newest run
// that worked and the newest that failed, of the backup job and of its
// watchdog, and the database's continuous archive (WAL-G).
type Backups struct {
	LastOK, LastFailed   *BackupRun
	WatchOK, WatchFailed *BackupRun
	// ArchivedAt and ArchiveFailedAt are the database's last archived and
	// last failed segment; both nil where nothing archives.
	ArchivedAt, ArchiveFailedAt *time.Time
}

func newer(a, b *BackupRun) bool { return a != nil && (b == nil || a.At.After(b.At)) }

func at(t time.Time) string { return t.UTC().Format("2 January 2006, 15:04") + " UTC" }

// size is a dump's size for a person: whole numbers from 1,000 up.
func size(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%d MB", (n+5e5)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%d KB", (n+500)/1e3)
	}
	return fmt.Sprintf("%d bytes", n)
}

// SameServer says whether storage named by host is on the installation's own
// server or cluster: a lost disk, or cluster, takes the backups with it.
func SameServer(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" || h == "localhost" || !strings.Contains(h, ".") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return strings.HasSuffix(h, ".svc") || strings.HasSuffix(h, ".cluster.local") || strings.HasSuffix(h, ".localhost")
}

// BackupsCheck checks that backups run every night, are encrypted, leave the
// server, and that someone is told when they stop.
func BackupsCheck(now time.Time, b Backups) Check {
	c := Check{Key: "backups", Title: "Backups", Risk: High, Doc: "SELF_HOSTING.md#backups"}
	var items []Item
	worst := Passed
	var found, fixes []string
	problem := func(s Status, what, fix string) {
		if s == Failed || worst == Passed {
			worst = s
		}
		found = append(found, what)
		if fix != "" && !contains(fixes, fix) {
			fixes = append(fixes, fix)
		}
	}
	if b.ArchivedAt != nil || b.ArchiveFailedAt != nil {
		detail := "nothing archived yet"
		if b.ArchivedAt != nil {
			detail = "last segment archived " + at(*b.ArchivedAt)
		}
		if b.ArchiveFailedAt != nil && (b.ArchivedAt == nil || b.ArchiveFailedAt.After(*b.ArchivedAt)) {
			detail += "; failing since " + at(*b.ArchiveFailedAt)
			problem(Failed, "The database's continuous archive (WAL-G) is failing.",
				"Look at the database's log: archiving stops when its storage cannot be reached or is full.")
		}
		items = append(items, Item{"Continuous archive", detail})
	}
	if b.LastOK == nil && b.LastFailed == nil {
		items = append(items, Item{"Nightly backup", "none has reported here"})
		c.list(items)
		c.Status = Attention
		c.Found = "No backup has reported to this installation yet: backup jobs report here from this release on."
		c.Fix = "Wait for the night's run, or take a backup now (docker compose exec backup backup-schedule.sh now; on Kubernetes, a job from the postgres-backup CronJob), and look at its log."
		if worst == Failed {
			c.Status, c.Found, c.Fix = Failed, found[0]+" "+c.Found, fixes[0]+" "+c.Fix
		}
		return c
	}
	if run := b.LastOK; run != nil {
		detail := at(run.At) + ": " + plural(run.Dumps, "dump", "dumps") + ", " + size(run.Bytes)
		if run.Encrypted != nil && *run.Encrypted {
			detail += ", encrypted"
		} else if run.Encrypted != nil {
			detail += ", not encrypted"
		}
		if run.Target != "" {
			detail += ", to " + run.Target
		}
		items = append(items, Item{"Last backup", detail})
	}
	if newer(b.LastFailed, b.LastOK) {
		items = append(items, Item{"Last run failed", at(b.LastFailed.At) + ": " + b.LastFailed.Detail})
		problem(Failed, "The last backup failed.", "Look at the backup job's log; the run above says where it stopped.")
	}
	switch {
	case b.LastOK == nil:
		problem(Failed, "No backup has worked yet.", "Look at the backup job's log; the run above says where it stopped.")
	case now.Sub(b.LastOK.At) > BackupMissing:
		problem(Failed, "No backup has worked for more than two days.", "Look at the backup job's log, and that the job is still scheduled.")
	case now.Sub(b.LastOK.At) > BackupLate:
		problem(Attention, "Last night's backup has not reported.", "Look at the backup job's log, and that the job is still scheduled.")
	}
	if run := b.LastOK; run != nil {
		if run.Encrypted != nil && !*run.Encrypted {
			problem(Attention, "Backups are not encrypted: whoever can read their storage can read the data.",
				"Make a key pair with ./setup.sh backup-key (on Kubernetes, as Backups in the guide shows) and keep the private key apart from the server.")
		}
		if SameServer(run.Target) {
			problem(Attention, "Backups stay on this server or cluster: a lost disk takes them with it.",
				"Point the backups at storage elsewhere: an S3 bucket of a provider, or another machine.")
		}
	}
	last := b.LastOK
	if newer(b.LastFailed, last) {
		last = b.LastFailed
	}
	if last != nil && !last.Alerts {
		problem(Attention, "Nobody is told by e-mail when a backup fails.", "Set ALERT_EMAIL, and an e-mail relay.")
	}
	if newer(b.WatchFailed, b.WatchOK) {
		items = append(items, Item{"Last check of a backup", at(b.WatchFailed.At) + ": " + b.WatchFailed.Detail})
		problem(Failed, "The check after the last backup found it missing or unreadable.", "Look at the backup job's log, and at the storage.")
	} else if b.WatchOK != nil {
		items = append(items, Item{"Last check of a backup", at(b.WatchOK.At) + ": it arrived and reads through"})
	}
	c.list(items)
	c.Status = worst
	if worst == Passed {
		c.Found = "Backups run every night, encrypted, to storage away from this server."
		return c
	}
	c.Found, c.Fix = strings.Join(found, " "), strings.Join(fixes, " ")
	return c
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// RestoreTest asks a person whether a backup was restored and checked.
func RestoreTest(conf *Confirmation, now time.Time) Check {
	return confirmed(Check{Key: "restore_test", Title: "Restore tested by a person", Risk: High, Doc: "SELF_HOSTING.md#restoring"},
		RestoreConfirmDays, "A backup was restored on a spare server or database, and the data in it was checked.",
		"Nobody has confirmed that a backup can be restored. A backup nobody has restored is a hope, not a backup.",
		"Restore the newest backup somewhere spare (Restoring, in the self-hosting guide), check the data, then confirm. It counts for 180 days.", conf, now)
}
