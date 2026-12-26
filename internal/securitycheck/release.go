package securitycheck

import (
	"fmt"
	"time"

	"github.com/mavericks-engine/mavericks/internal/buildinfo"
)

// UpdateConfirmDays is how long a person's word that the release was
// compared with the newest one counts, when the update check is off.
const UpdateConfirmDays = 30

// Release is what the installation runs, and what was published.
type Release struct {
	Running string // buildinfo.Version
	// CheckOn: the operator lets the gateway ask which release is the
	// newest (UPDATE_CHECK). Off, a person compares.
	CheckOn bool
	// Latest is the newest published release, with its page; "" when it
	// was not asked or the asking failed (Err).
	Latest, LatestURL string
	// SecuritySince is the newest release with security fixes, as the
	// newest release's notes say: a release older than it lacks them.
	SecuritySince string
	Asked         time.Time
	Err           error
	// Postgres is the database server's version ("16.6"), PostgresMajor
	// its first number; "" and 0 when it could not be read.
	Postgres      string
	PostgresMajor int
	// Page lists the releases.
	Page string
}

// Releases checks that the installation runs the newest release, and a
// database the release is tested with.
func Releases(r Release, conf *Confirmation, now time.Time) Check {
	c := Check{Key: "release", Title: "Release and updates", Risk: High, Doc: "SELF_HOSTING.md#upgrading"}
	items := []Item{{"This installation", buildinfo.Describe(r.Running)}}
	postgresOld := r.PostgresMajor > 0 && r.PostgresMajor < buildinfo.TestedPostgresMajor
	switch {
	case r.Postgres == "":
	case postgresOld:
		items = append(items, Item{"Database", fmt.Sprintf("PostgreSQL %s, older than PostgreSQL %d, which this release is tested with", r.Postgres, buildinfo.TestedPostgresMajor)})
	default:
		items = append(items, Item{"Database", "PostgreSQL " + r.Postgres})
	}
	if r.Latest != "" {
		items = append(items, Item{"Newest release", r.Latest + ", asked " + day(r.Asked)})
	}
	withDatabase := func(c Check) Check {
		if postgresOld && c.Status == Passed {
			c.Status = Attention
			c.Found += fmt.Sprintf(" The database is older than PostgreSQL %d.", buildinfo.TestedPostgresMajor)
			c.Fix = "Move the data to the database server of this release: see Upgrading in the self-hosting guide."
		}
		c.list(items)
		return c
	}
	running := r.Running
	switch {
	case !buildinfo.IsRelease(running):
		c.Status, c.Found = NotApplicable, "This installation is not built from a release, so there is no release to compare it with."
		c.list(items)
		if postgresOld {
			c.Status, c.Fix = Attention, "Move the data to a newer database server: see Upgrading in the self-hosting guide."
		}
		return c
	case !r.CheckOn:
		c.URL, c.URLText = r.Page, "Open the releases"
		c = confirmed(c, UpdateConfirmDays,
			"I compared this installation's release with the newest one, and upgraded it if it was older.",
			"The update check is off, so nobody has compared this release with the newest one.",
			"Compare it with the releases page and upgrade if it is older, then confirm: it counts for 30 days. "+
				"Or set UPDATE_CHECK=true, and the gateway asks GitHub once a day.", conf, now)
		return withDatabase(c)
	case r.Err != nil:
		c.Status, c.Found = Attention, "The newest release could not be asked for: "+r.Err.Error()
		c.Fix = "Let the gateway out to that address over HTTPS (port 443): api.github.com, unless UPDATE_CHECK_URL names another. Or set UPDATE_CHECK=false and compare by hand."
		c.list(items)
		return c
	}
	if c.URL, c.URLText = r.LatestURL, "What changed in "+r.Latest; c.URL == "" {
		c.URL, c.URLText = r.Page, "Open the releases"
	}
	switch {
	case r.SecuritySince != "" && buildinfo.Compare(running, r.SecuritySince) < 0:
		c.Status, c.Found = Failed, fmt.Sprintf("This installation runs %s, and release %s fixes security problems in it.", running, r.SecuritySince)
		if r.SecuritySince != r.Latest {
			c.Found += " The newest release is " + r.Latest + "."
		}
		c.Fix = "Upgrade to the newest release: ./setup.sh upgrade, or the upgrade steps of the self-hosting guide on Kubernetes."
	case buildinfo.Compare(running, r.Latest) < 0:
		c.Status, c.Found = Attention, fmt.Sprintf("Release %s is out; this installation runs %s.", r.Latest, running)
		c.Fix = "Read what changed, then upgrade: ./setup.sh upgrade, or the upgrade steps of the self-hosting guide on Kubernetes."
	default:
		c.Status, c.Found = Passed, "This installation runs the newest release."
	}
	return withDatabase(c)
}
