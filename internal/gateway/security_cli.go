package gateway

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/mavericks-engine/mavericks/internal/securitycheck"
)

var cliWords = map[securitycheck.Status]string{
	securitycheck.Passed: "ok", securitycheck.Attention: "warn", securitycheck.Failed: "FAIL",
	securitycheck.Confirm: "ask", securitycheck.NotApplicable: "--",
}

// PrintInstallationChecks runs the installation's checks, as the platform
// administrators' Security check page does, and prints a line each, with
// what to do under what needs it: what `gateway security-check` shows for
// ./setup.sh check and kubectl exec. Nothing is recorded. It returns 1 when a
// check failed, 0 otherwise: what only a person can confirm is asked in the
// console, where it is recorded.
func PrintInstallationChecks(ctx context.Context, d SecurityWatchDeps, hosting string, dedicated bool, out io.Writer) int {
	s := d.checker()
	s.hosting, s.dedicated = hosting, dedicated
	checks, err := s.installationChecks(ctx, time.Now())
	if err != nil {
		_, _ = fmt.Fprintf(out, "  FAIL  the checks could not run: %v\n", err)
		return 1
	}
	securitycheck.Sort(checks)
	code := 0
	for _, c := range checks {
		_, _ = fmt.Fprintf(out, "  %-6s%s: %s\n", cliWords[c.Status], c.Title, c.Found)
		if c.Fix != "" && c.Status != securitycheck.Passed {
			_, _ = fmt.Fprintf(out, "        %s\n", c.Fix)
		}
		if c.Status == securitycheck.Failed {
			code = 1
		}
	}
	return code
}
