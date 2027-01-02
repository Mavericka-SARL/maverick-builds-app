package gateway

// The AI Advisor creates a scenario or forecast version (docs/
// ADVISOR_FORECASTING_PLAN.md, stage 7c; section 3 of the plan): a member of
// a dimension the developer let business users maintain, added as the person
// through the route they use themselves, under its checks (the dimension is
// business-maintained, the person may change its members, the parent is one
// they may write). Creating it writes no value: values proposed into it are
// proposals like any other (ACT-02).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/aiassistant/providers"
	"github.com/mavericks-engine/mavericks/internal/reporting"
)

func init() {
	advisorTools = append(advisorTools[:len(advisorTools)-2:len(advisorTools)-2], append([]advisorTool{
		{def: providers.ToolDef{Name: "create_scenario",
			Description: "Adds a member to a dimension business users maintain (a scenario or a forecast round), as this person, so figures can be proposed into it apart from the official ones. Only dimensions the model lets business users maintain; it writes no value.",
			Parameters: schema(`"dimension_id":{"type":"string"},"label":{"type":"string","description":"the name it shows"},`+
				`"code":{"type":"string","description":"optional; made from the label when left out"},"parent_code":{"type":"string","description":"optional: the member it goes under"}`,
				"dimension_id", "label")},
			run: func(ctx context.Context, t *advisorTurn, args json.RawMessage) (any, error) {
				return t.createScenario(ctx, args)
			}},
	}, advisorTools[len(advisorTools)-2:]...)...)
}

func (t *advisorTurn) createScenario(ctx context.Context, args json.RawMessage) (any, error) {
	h := t.s.h
	var in struct {
		DimensionID string `json:"dimension_id"`
		Label       string `json:"label"`
		Code        string `json:"code"`
		ParentCode  string `json:"parent_code"`
	}
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Label) == "" {
		return nil, errors.New("invalid_request: a scenario needs a label")
	}
	if mode, _, err := h.advisorPolicyFor(ctx, t.person.UserID, t.hj.job.ModelID, "create_scenarios"); err != nil {
		return nil, err
	} else if mode != policyAutomatic && mode != policyLimited {
		return nil, errors.New("refused: the model's developer does not let the AI Advisor create scenarios for this person; they can add one themselves")
	}
	var maintained bool
	err := h.db.QueryRow(ctx, `
		SELECT d.business_maintained FROM model.dimension_def d
		JOIN core.model m ON m.id = $2::uuid
		WHERE d.id = $1::uuid AND d.model_id = m.id AND d.revision_id = m.active_revision_id`, in.DimensionID, t.hj.job.ModelID).Scan(&maintained)
	if err != nil {
		return nil, errors.New("not_found: no dimension of this model has that id")
	}
	if !maintained {
		return nil, errors.New("refused: business users do not maintain this dimension's members; its developer does")
	}
	body := map[string]any{"label": strings.TrimSpace(in.Label)}
	if in.Code != "" {
		body["code"] = strings.TrimSpace(in.Code)
	}
	if in.ParentCode != "" {
		var parent string
		if err := h.db.QueryRow(ctx, `SELECT id::text FROM model.dimension_member WHERE dimension_id = $1::uuid AND code = $2`,
			in.DimensionID, in.ParentCode).Scan(&parent); err != nil {
			return nil, fmt.Errorf("not_found: no member %q in that dimension", in.ParentCode)
		}
		body["parent_member_id"] = parent
	}
	resp, err := t.s.reader.AdvisorWrite(ctx, t.hj.job.Subject, reporting.Request{Method: http.MethodPost,
		Path: "/api/dimensions/" + in.DimensionID + "/members", Body: body, AppID: t.hj.job.ApplicationID, ModelID: t.hj.job.ModelID})
	if err != nil {
		return nil, err
	}
	var out map[string]any
	_ = json.Unmarshal(resp.Body, &out)
	if resp.Status >= 300 {
		msg, _ := out["error"].(string)
		return nil, fmt.Errorf("refused: %s", firstNonEmpty(msg, http.StatusText(resp.Status)))
	}
	return map[string]any{"member": out, "note": "Added. Values proposed into it still need the model's policy for proposed values."}, nil
}
