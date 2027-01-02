package gateway

// What the AI Advisor reads of a model for one person (stage 6, CTX-01,
// CTX-02, ROL-01 to ROL-03, D27): the model's structure in its live
// revision, read when the Advisor works, as that person may see it (without
// the metrics and members their access rules hide or the dashboards they
// cannot open); the model's description and their own business roles'; and
// the internal documents linked to the model that they may read, at the
// version in effect. Descriptions guide; they grant nothing (ROL-02): the
// model's access rules decide what is read.

import (
	"context"
	"errors"
	"strings"

	"github.com/mavericks-engine/mavericks/internal/advisorctx"
)

type advisorKnowledgeDoc struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	Version       int    `json:"version"`
	EffectiveFrom string `json:"effective_from"`
	Characters    int    `json:"characters"`
}

type advisorKnowledge struct {
	ModelID   string                `json:"model_id"`
	ModelName string                `json:"model_name"`
	Context   string                `json:"context"`
	Roles     []string              `json:"roles"`
	Documents []advisorKnowledgeDoc `json:"documents"`
}

// advisorKnowledgeFor is what the Advisor may know of modelID when working
// for a.
func (h *handler) advisorKnowledgeFor(ctx context.Context, a *actor, modelID string) (advisorKnowledge, error) {
	k := advisorKnowledge{ModelID: modelID, Roles: []string{}, Documents: []advisorKnowledgeDoc{}}
	db := h.db.For(ctx)
	// The person's business roles of the model's workspace.
	roleIDs := []string{}
	rows, err := h.db.Query(ctx, `
		SELECT br.id::text, br.name FROM identity.business_role_member brm
		JOIN identity.business_role br ON br.id = brm.role_id
		JOIN core.model m ON m.id = $2::uuid JOIN core.application app ON app.id = m.application_id
		JOIN core.workspace ws ON ws.id = br.workspace_id
		WHERE brm.user_id = $1::uuid
		  AND (br.workspace_id = app.workspace_id OR (app.workspace_id IS NULL AND ws.customer_id = app.customer_id))
		ORDER BY br.name`, a.UserID, modelID)
	if err != nil {
		return k, err
	}
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			roleIDs = append(roleIDs, id)
			k.Roles = append(k.Roles, name)
		}
	}
	rows.Close()

	snap, err := advisorctx.Read(ctx, db, modelID)
	switch {
	case errors.Is(err, advisorctx.ErrNoLiveRevision):
		k.ModelName = snap.ModelName
	case err != nil:
		return k, err
	default:
		k.ModelName = snap.ModelName
		items, err := h.itemsFor(ctx, a, modelID, snap.RevisionID, snap.Items, roleIDs)
		if err != nil {
			return k, err
		}
		k.Context = advisorctx.Write(k.ModelName, items)
	}

	// Documents: linked to the model, the version in effect today, read by
	// everyone who can open it unless the document names its roles and
	// people (D26, D27).
	drows, err := h.db.Query(ctx, `
		SELECT d.id::text, d.title, v.version, to_char(v.effective_from, 'YYYY-MM-DD'), length(v.text)
		FROM service.document d
		JOIN service.document_model dm ON dm.document_id = d.id AND dm.model_id = $1::uuid
		JOIN LATERAL (SELECT version, effective_from, text FROM service.document_version
		              WHERE document_id = d.id AND effective_from <= current_date ORDER BY version DESC LIMIT 1) v ON true
		WHERE (cardinality(d.role_ids) = 0 AND cardinality(d.user_ids) = 0) OR d.role_ids && $2::uuid[] OR $3::uuid = ANY(d.user_ids)
		ORDER BY d.title, d.id`, modelID, roleIDs, a.UserID)
	if err != nil {
		return k, err
	}
	defer drows.Close()
	for drows.Next() {
		var doc advisorKnowledgeDoc
		if err := drows.Scan(&doc.ID, &doc.Title, &doc.Version, &doc.EffectiveFrom, &doc.Characters); err != nil {
			return k, err
		}
		k.Documents = append(k.Documents, doc)
	}
	return k, drows.Err()
}

// itemsFor is the model's items as a may read them: no metric or member
// their access rules hide (in a grid's or dimension's list either), no
// dashboard they cannot open, only their own roles' descriptions.
func (h *handler) itemsFor(ctx context.Context, a *actor, modelID, liveRev string, all []advisorctx.Item, roleIDs []string) ([]advisorctx.Item, error) {
	hiddenByDim, metricRules, err := h.hiddenMemberFilter(ctx, a, modelID, liveRev)
	if err != nil {
		return nil, err
	}
	// Metrics hidden from them, by lineage (the items' key) and name shown.
	hiddenMetric := map[string]bool{}
	hiddenMetricName := map[string]bool{}
	rows, err := h.db.Query(ctx, `SELECT id::text, lineage_id::text, name, COALESCE(label, '') FROM model.metric_def
		WHERE model_id = $1::uuid AND (revision_id = $2::uuid OR revision_id IS NULL)`, modelID, liveRev)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, lineage, name, label string
		if rows.Scan(&id, &lineage, &name, &label) == nil && metricRules[id] == "hidden" {
			hiddenMetric["metric:"+lineage] = true
			hiddenMetricName[name] = true
			if label != "" {
				hiddenMetricName[label] = true
			}
		}
	}
	rows.Close()
	// Members hidden from them, by their dimension's lineage and label.
	hiddenMember := map[string]map[string]bool{}
	if len(hiddenByDim) > 0 {
		rows, err := h.db.Query(ctx, `SELECT d.id::text, d.lineage_id::text, m.code, m.label FROM model.dimension_def d
			JOIN model.dimension_member m ON m.dimension_id = d.id
			WHERE d.model_id = $1::uuid AND (d.revision_id = $2::uuid OR d.revision_id IS NULL)`, modelID, liveRev)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var dimID, lineage, code, label string
			if rows.Scan(&dimID, &lineage, &code, &label) == nil && hiddenByDim[dimID][code] {
				key := "dimension:" + lineage
				if hiddenMember[key] == nil {
					hiddenMember[key] = map[string]bool{}
				}
				hiddenMember[key][label] = true
			}
		}
		rows.Close()
	}
	// Dashboards they may open, by name in the live revision.
	open := map[string]bool{}
	drows, err := h.db.Query(ctx, `SELECT id::text, name FROM model.dashboard_def
		WHERE model_id = $1::uuid AND (revision_id = $2::uuid OR revision_id IS NULL)`, modelID, liveRev)
	if err != nil {
		return nil, err
	}
	type dash struct{ id, name string }
	var dashes []dash
	for drows.Next() {
		var d dash
		if drows.Scan(&d.id, &d.name) == nil {
			dashes = append(dashes, d)
		}
	}
	drows.Close()
	for _, d := range dashes {
		if h.mayOpenDashboard(ctx, a, d.id) {
			open[d.name] = true
		}
	}
	mine := map[string]bool{}
	for _, id := range roleIDs {
		mine["role:"+id] = true
	}

	out := make([]advisorctx.Item, 0, len(all))
	for _, it := range all {
		switch it.Kind {
		case "metric":
			if hiddenMetric[it.Key] {
				continue
			}
		case "grid":
			it.Text = dropFromList(it.Text, "metrics: ", hiddenMetricName)
		case "dimension":
			if hm := hiddenMember[it.Key]; len(hm) > 0 {
				for _, prefix := range []string{"members: ", "at the top: "} {
					it.Text = dropFromList(it.Text, prefix, hm)
				}
			}
		case "dashboard":
			if !open[it.Name] {
				continue
			}
		case "role":
			if !mine[it.Key] {
				continue
			}
		}
		out = append(out, it)
	}
	return out, nil
}

// dropFromList removes names from the comma-separated list after prefix in
// text ("by A × B; metrics: X, Y" without Y).
func dropFromList(text, prefix string, names map[string]bool) string {
	i := strings.Index(text, prefix)
	if i < 0 || len(names) == 0 {
		return text
	}
	start := i + len(prefix)
	end := strings.Index(text[start:], "; ")
	tail := ""
	if end >= 0 {
		tail = text[start+end:]
		end += start
	} else {
		end = len(text)
	}
	kept := []string{}
	for _, n := range strings.Split(text[start:end], ", ") {
		bare := n
		if j := strings.Index(n, " ("); j > 0 {
			bare = n[:j]
		}
		if !names[n] && !names[bare] {
			kept = append(kept, n)
		}
	}
	return text[:start] + strings.Join(kept, ", ") + tail
}

// advisorDocHit is a passage of a document that matched a search.
type advisorDocHit struct {
	DocumentID string  `json:"document_id"`
	Title      string  `json:"title"`
	Version    int     `json:"version"`
	Passage    string  `json:"passage"`
	Rank       float32 `json:"rank"`
}

// searchAdvisorDocuments finds query in the documents of modelID that a may
// read (linked to the model; its roles and people where it names them), in the
// version in effect: PostgreSQL text search, no vector database (CTX-04).
// A passage needs any of the words, not all: the AI often asks with many key
// words at once, which no passage holds together. Documents with every word
// come first, then those with more of the words.
func (h *handler) searchAdvisorDocuments(ctx context.Context, a *actor, modelID, query string, limit int) ([]advisorDocHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return []advisorDocHit{}, nil
	}
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	rows, err := h.db.Query(ctx, `
		WITH mine AS (
		    SELECT brm.role_id FROM identity.business_role_member brm WHERE brm.user_id = $1::uuid),
		q AS (SELECT websearch_to_tsquery('simple', $3) AS all_words,
		             replace(plainto_tsquery('simple', $3)::text, ' & ', ' | ')::tsquery AS any_word,
		             tsvector_to_array(to_tsvector('simple', $3)) AS words)
		SELECT d.id::text, d.title, v.version,
		       ts_headline('simple', v.text, q.any_word, 'MaxWords=40, MinWords=15, MaxFragments=2, FragmentDelimiter=" … "'),
		       ts_rank(v.search, q.any_word)
		FROM service.document d
		JOIN service.document_model dm ON dm.document_id = d.id AND dm.model_id = $2::uuid
		JOIN LATERAL (SELECT version, text, search FROM service.document_version
		              WHERE document_id = d.id AND effective_from <= current_date ORDER BY version DESC LIMIT 1) v ON true,
		     q
		WHERE v.search @@ q.any_word
		  AND ((cardinality(d.role_ids) = 0 AND cardinality(d.user_ids) = 0) OR d.role_ids && ARRAY(SELECT role_id FROM mine) OR $1::uuid = ANY(d.user_ids))
		ORDER BY v.search @@ q.all_words DESC,
		         cardinality(ARRAY(SELECT unnest(tsvector_to_array(v.search)) INTERSECT SELECT unnest(q.words))) DESC,
		         ts_rank(v.search, q.any_word) DESC, d.title
		LIMIT $4`, a.UserID, modelID, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []advisorDocHit{}
	for rows.Next() {
		var hit advisorDocHit
		if err := rows.Scan(&hit.DocumentID, &hit.Title, &hit.Version, &hit.Passage, &hit.Rank); err != nil {
			return nil, err
		}
		out = append(out, hit)
	}
	return out, rows.Err()
}
