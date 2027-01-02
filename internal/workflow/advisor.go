package workflow

// An automation rule may ask the AI Advisor to investigate (docs/
// ADVISOR_FORECASTING_PLAN.md, stage 8, TRG-01): its trigger fires, and the
// gateway starts one investigation for each person of the roles the rule
// names who may see what fired it. This package knows nothing of the
// Advisor: the gateway registers SetAdvisorStarter when it starts.

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RuleActionAdvisor is a rule that asks the AI Advisor to investigate.
const RuleActionAdvisor = "advisor"

// AdvisorStart is a rule's firing, for the gateway to turn into
// investigations.
type AdvisorStart struct {
	ApplicationID, RevisionID string
	// Settings: the rule's advisor settings (roles, brief, research, notify).
	Settings json.RawMessage
	// CausedBy: the person whose action fired it ("" for a schedule);
	// SavedBy: the developer who last saved the rule.
	CausedBy, SavedBy string
	Caller            string
	RuleID, RuleName  string
	TriggerType       string
	// Payload: what fired it (the grid, metric and members of a change; a
	// workflow's step; a threshold crossed).
	Payload map[string]string
}

// AdvisorStarter starts a rule's investigations in pool's database and says
// how many it queued.
type AdvisorStarter func(ctx context.Context, pool *pgxpool.Pool, req AdvisorStart) (queued int, note string, err error)

var advisorStarter atomic.Value // AdvisorStarter

// SetAdvisorStarter registers the gateway's investigation starter.
func SetAdvisorStarter(f AdvisorStarter) { advisorStarter.Store(f) }

// ErrAdvisorUnavailable: this gateway cannot start investigations.
var ErrAdvisorUnavailable = errors.New("the AI Advisor is not installed on this server")

func startAdvisor(ctx context.Context, pool *pgxpool.Pool, req AdvisorStart) (int, string, error) {
	f, _ := advisorStarter.Load().(AdvisorStarter)
	if f == nil || pool == nil {
		return 0, "", ErrAdvisorUnavailable
	}
	return f(ctx, pool, req)
}
