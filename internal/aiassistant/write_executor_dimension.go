package aiassistant

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/mavericks-engine/mavericks/internal/crudapp"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/metricformula"
	"github.com/mavericks-engine/mavericks/internal/tags"
)

// firstNonEmpty returns the first of its arguments that is not blank.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// resolveDimensionRef resolves a dimension named by id or name into the
// working revision (requireInModel: another model's dimension is refused,
// another revision's is remapped to its counterpart or refused). An
// unscoped executor (revID from the params) resolves a name within revID.
func (e *WriteExecutor) resolveDimensionRef(ctx context.Context, ref, revID string) (string, error) {
	if e.revID == "" && !uuidShaped(ref) {
		var id string
		if err := e.pool.QueryRow(ctx, `
			SELECT id::text FROM model.dimension_def
			WHERE model_id=$1::uuid AND revision_id IS NOT DISTINCT FROM NULLIF($2,'')::uuid AND name=$3
		`, e.modelID, revID, ref).Scan(&id); err != nil {
			return "", fmt.Errorf("dimension %q not found in the working revision — pass its exact name or id", ref)
		}
		return id, nil
	}
	return e.requireInModel(ctx, "dimension", ref)
}

// ── update_dimension ──────────────────────────────────────────────────────────

// optionalRef reads a nullable reference field of update_dimension: absent
// or "" = not given, JSON null = clear, a string = set to it.
func optionalRef(sent map[string]json.RawMessage, key string) (given bool, value *string, err error) {
	raw, ok := sent[key]
	if !ok {
		return false, nil, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return true, nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return false, nil, fmt.Errorf("%s must be a string or null", key)
	}
	if strings.TrimSpace(s) == "" {
		return false, nil, nil
	}
	s = strings.TrimSpace(s)
	return true, &s, nil
}

// updateDimension is the AI Developer's twin of the developer console's
// PATCH /api/developer/dimensions/{id}: a partial update (a field left out
// keeps its value) of the name, the rollup rule, the parent dimension and
// the property grouping, checked by the same shared rules —
// metricformula.ValidateParentDimension, metricformula.PlanGroupingPatch
// (ValidateGrouping, the DIMENSION_IN_USE refusal on clearing or replacing
// a grouping's source) and the DIMENSION_NAME_TAKEN refusal. The parent and
// the source are named by id or name and resolve within the working
// revision. dimension_type and the time settings are immutable, as there.
//
// The developer path recalculates the metrics reading the dimension when
// the grouping changes; here the write lands in the AI's draft, and
// promoting the draft recomputes every calculated metric of the revision
// (activateRevision).
func (e *WriteExecutor) updateDimension(ctx context.Context, raw json.RawMessage) (string, string, error) {
	var p struct {
		DimensionID   string    `json:"dimension_id"`
		Name          string    `json:"name"`
		Tags          *[]string `json:"tags"`
		DeriveMembers bool      `json:"derive_members"`
		// Read from sent below: a string, or null to clear.
		ParentDimensionID   json.RawMessage `json:"parent_dimension_id"`
		ParentDimensionName json.RawMessage `json:"parent_dimension_name"`
		SourceDimensionID   json.RawMessage `json:"source_dimension_id"`
		SourceDimensionName json.RawMessage `json:"source_dimension_name"`
		SourceProperty      json.RawMessage `json:"source_property"`
		// Users add, rename and remove its members.
		BusinessMaintained *bool `json:"business_maintained"`
		// EditorRoles: which business roles of them may ([] lifts it).
		EditorRoles *[]string `json:"editor_roles"`
		// Label: the display name selectors and headers show; "" clears it.
		Label *string `json:"label"`
		// AggRule: how its members total (migration 174); omitted keeps it.
		AggRule *string `json:"agg_rule"`
		// FormatProperty: the property its members take their number format
		// from (migration 190); "" for none, omitted keeps it.
		FormatProperty *string `json:"format_property"`
	}
	var sent map[string]json.RawMessage
	if err := decodeParams(raw, &p); err != nil {
		return "", "", fmt.Errorf("invalid params: %w", err)
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		return "", "", fmt.Errorf("invalid params: %w", err)
	}
	if strings.TrimSpace(p.DimensionID) == "" {
		return "", "", fmt.Errorf("dimension_id is required (the dimension's id or exact name)")
	}
	dimID, err := e.requireInModel(ctx, "dimension", strings.TrimSpace(p.DimensionID))
	if err != nil {
		return "", "", err
	}
	var modelID, revisionID, dimType, curName string
	if err := e.pool.QueryRow(ctx, `
		SELECT model_id::text, COALESCE(revision_id::text,''), dimension_type, name
		FROM model.dimension_def WHERE id=$1::uuid
	`, dimID).Scan(&modelID, &revisionID, &dimType, &curName); err != nil {
		return "", "", fmt.Errorf("load dimension: %w", err)
	}
	if p.AggRule != nil {
		if err := metricformula.CheckDimensionTotalRule(*p.AggRule, dimType); err != nil {
			return "", "", err
		}
	}

	// The parent dimension: parent_dimension_id or parent_dimension_name,
	// null clears (detaches).
	parentSent, parentRef, err := optionalRef(sent, "parent_dimension_id")
	if err != nil {
		return "", "", err
	}
	if !parentSent {
		if parentSent, parentRef, err = optionalRef(sent, "parent_dimension_name"); err != nil {
			return "", "", err
		}
	}
	var newParent *string
	if parentRef != nil {
		pid, err := e.resolveDimensionRef(ctx, *parentRef, revisionID)
		if err != nil {
			return "", "", fmt.Errorf("%s: parent dimension: %w", metricformula.CodeInvalidParentDimension, err)
		}
		if err := metricformula.ValidateParentDimension(ctx, e.pool, metricformula.ParentDimension{
			ModelID: modelID, RevisionID: revisionID, DimensionID: dimID, DimensionType: dimType,
			ParentDimensionID: pid,
		}); err != nil {
			return "", "", err
		}
		newParent = &pid
	}

	// The property grouping: source_dimension_id or source_dimension_name
	// (null clears the grouping), source_property, derive_members.
	sourceSent, sourceRef, err := optionalRef(sent, "source_dimension_id")
	if err != nil {
		return "", "", err
	}
	if !sourceSent {
		if sourceSent, sourceRef, err = optionalRef(sent, "source_dimension_name"); err != nil {
			return "", "", err
		}
	}
	var source *string
	if sourceRef != nil {
		sid, err := e.resolveDimensionRef(ctx, *sourceRef, revisionID)
		if err != nil {
			return "", "", fmt.Errorf("%s: source dimension: %w", metricformula.CodeInvalidGrouping, err)
		}
		source = &sid
	}
	propSent, prop, err := optionalRef(sent, "source_property")
	if err != nil {
		return "", "", err
	}
	if raw, ok := sent["source_property"]; ok && !propSent && strings.TrimSpace(string(raw)) != "null" {
		// "" clears the property, as the PATCH treats it.
		propSent, prop = true, nil
	}

	name := strings.TrimSpace(p.Name)
	if err := metricformula.CheckRenameFreeOfOtherKind(ctx, e.pool, dimID, name, "dimension"); err != nil {
		return "", "", err
	}
	if name == "" && p.Tags == nil && !parentSent && !sourceSent && !propSent && !p.DeriveMembers && p.BusinessMaintained == nil && p.Label == nil && p.EditorRoles == nil && p.AggRule == nil && p.FormatProperty == nil {
		return "", "", fmt.Errorf("nothing to change: provide name, label, tags, parent_dimension_id, " +
			"source_dimension_id, source_property, business_maintained, editor_roles, agg_rule, format_property or derive_members")
	}
	if p.Label != nil && len(strings.TrimSpace(*p.Label)) > 80 {
		return "", "", fmt.Errorf("label: at most 80 characters")
	}

	grouping, err := metricformula.PlanGroupingPatch(ctx, e.pool, dimID, metricformula.GroupingPatchRequest{
		SourceSent: sourceSent, Source: source,
		PropertySent: propSent, Property: prop,
		Derive:     p.DeriveMembers,
		ParentSent: parentSent, NewParent: newParent,
	})
	if err != nil {
		return "", "", err
	}

	var newTags []string
	if p.Tags != nil {
		newTags = tags.Clean(*p.Tags)
	}
	// How its members total (migration 174), once every check passed.
	if p.AggRule != nil && *p.AggRule != "" {
		if _, err := e.pool.Exec(ctx, `UPDATE model.dimension_def SET agg_rule=$2 WHERE id=$1::uuid`, dimID, *p.AggRule); err != nil {
			return "", "", fmt.Errorf("set the dimension's total rule: %w", err)
		}
	}
	if _, err := e.pool.Exec(ctx, `
		UPDATE model.dimension_def
		SET name=COALESCE(NULLIF($2,''), name),
		    parent_dimension_id=CASE WHEN $4::boolean THEN $3::uuid ELSE parent_dimension_id END,
		    tags=COALESCE($5, tags),
		    source_dimension_id=CASE WHEN $6::boolean THEN $7::uuid ELSE source_dimension_id END,
		    source_property=CASE WHEN $6::boolean THEN $8 ELSE source_property END
		WHERE id=$1::uuid`,
		dimID, name, newParent, parentSent, newTags,
		grouping.Write, grouping.Source, grouping.Property); err != nil {
		if metricformula.IsUniqueViolation(err) {
			return "", "", metricformula.DimensionNameTaken(err, name)
		}
		return "", "", fmt.Errorf("update dimension: %w", err)
	}
	// A changed or cleared parent dimension takes along the members' parents
	// in the old one (O078), as the developer's update does.
	var clearedParents int64
	if parentSent {
		if clearedParents, err = metricformula.ClearStrayMemberParents(ctx, e.pool, dimID); err != nil {
			return "", "", err
		}
	}
	// A rename carries into the formulas, highlight rules and data exports
	// naming the dimension, as the developer's rename does.
	var renamedIn []string
	if name != "" && name != curName {
		if renamedIn, err = metricformula.RenameDimensionInFormulas(ctx, e.pool, dimID, curName, name); err != nil {
			return "", "", fmt.Errorf("rename %s in the formulas that name it: %w", curName, err)
		}
	}

	if p.Label != nil {
		if _, err := e.pool.Exec(ctx, `UPDATE model.dimension_def SET label=NULLIF($2,'') WHERE id=$1::uuid`, dimID, strings.TrimSpace(*p.Label)); err != nil {
			return "", "", fmt.Errorf("update dimension: %w", err)
		}
	}
	if p.BusinessMaintained != nil {
		if *p.BusinessMaintained {
			if err := metricformula.CheckBusinessMaintainable(ctx, e.pool, dimID); err != nil {
				return "", "", err
			}
		}
		if _, err := e.pool.Exec(ctx, `UPDATE model.dimension_def SET business_maintained=$2 WHERE id=$1::uuid`, dimID, *p.BusinessMaintained); err != nil {
			return "", "", fmt.Errorf("update dimension: %w", err)
		}
	}
	if p.FormatProperty != nil {
		prop, err := metricformula.CheckFormatProperty(ctx, e.pool, dimID, *p.FormatProperty)
		if err != nil {
			return "", "", err
		}
		if _, err := e.pool.Exec(ctx, `UPDATE model.dimension_def SET format_property=$2 WHERE id=$1::uuid`, dimID, prop); err != nil {
			return "", "", fmt.Errorf("update dimension: %w", err)
		}
	}

	if p.EditorRoles != nil {
		roles := *p.EditorRoles
		if roles == nil {
			roles = []string{}
		}
		if err := crudapp.CheckEditorRoles(ctx, e.pool, dimID, roles); err != nil {
			return "", "", err
		}
		if _, err := e.pool.Exec(ctx, `UPDATE model.dimension_def SET editor_roles=$2 WHERE id=$1::uuid`, dimID, roles); err != nil {
			return "", "", fmt.Errorf("update dimension: %w", err)
		}
	}

	display := curName
	if name != "" {
		display = name
	}
	var changes []string
	if p.EditorRoles != nil {
		if len(*p.EditorRoles) > 0 {
			changes = append(changes, "only "+strings.Join(*p.EditorRoles, ", ")+" (and administrators) change its members")
		} else {
			changes = append(changes, "every user who maintains it may change its members")
		}
	}
	if p.BusinessMaintained != nil {
		if *p.BusinessMaintained {
			changes = append(changes, "users now maintain its members")
		} else {
			changes = append(changes, "its members are the developer's again")
		}
	}
	if name != "" && name != curName {
		changes = append(changes, fmt.Sprintf("renamed from '%s'", curName))
		if len(renamedIn) > 0 {
			changes = append(changes, fmt.Sprintf("%d formula(s) naming it now use the new name", len(renamedIn)))
		}
	}
	if p.Label != nil {
		if l := strings.TrimSpace(*p.Label); l != "" {
			changes = append(changes, fmt.Sprintf("shown as '%s'", l))
		} else {
			changes = append(changes, "shown by its name")
		}
	}
	if p.Tags != nil {
		changes = append(changes, "tags set")
	}
	if parentSent {
		if parentRef == nil {
			changes = append(changes, "detached from its parent dimension")
		} else {
			changes = append(changes, "parent dimension "+*parentRef)
		}
	}
	if grouping.Write {
		if grouping.Source == nil {
			changes = append(changes, "property grouping cleared")
		} else {
			changes = append(changes, "groups the source dimension's members by "+*grouping.Property)
		}
	}
	if grouping.Derive {
		missing, err := metricformula.MissingGroupingMembers(ctx, e.pool, dimID, *grouping.Source, *grouping.Property)
		if err != nil {
			return "", "", fmt.Errorf("derive grouping members: %w", err)
		}
		var added []string
		if err := e.checkMembers(ctx, dimID, len(missing)); err != nil {
			return "", "", err
		}
		if len(missing) > 0 {
			if added, err = metricformula.DeriveGroupingMembers(ctx, e.pool, dimID, missing); err != nil {
				return "", "", fmt.Errorf("derive grouping members: %w", err)
			}
		}
		if len(added) > 0 {
			changes = append(changes, fmt.Sprintf("derived %d member(s): %s", len(added), strings.Join(added, ", ")))
		} else {
			changes = append(changes, "no new members to derive")
		}
	}
	if clearedParents > 0 {
		changes = append(changes, fmt.Sprintf("%d member(s) whose parent was in the former parent dimension are now at its top level", clearedParents))
	}
	msg := fmt.Sprintf("Dimension '%s' updated (id: %s)", display, dimID)
	if len(changes) > 0 {
		msg += ": " + strings.Join(changes, "; ")
	}
	return msg, "", nil
}
