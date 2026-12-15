package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mavericks-engine/mavericks/pkg/tenantdb"
)

// A records widget's read (POST /api/forms/{id}/records/query) is tagged
// as a grid read is (grid_change_scope.go): the model's other generation and
// the database's snapshot. A poll sending the tag back is answered 304 unless
// a record of its table, or of a table its records belong to (parent
// approval, record_parent_status.go), changed since — a runtime.record_change
// row the snapshot does not see (migration 212) — or a member of a dimension
// its fields name or its table keeps. A table or board was never read again
// until the page was, so another person's record did not show; a Gantt read
// its 1,000 records every 20 seconds whether or not one had changed. Now
// they ask every two seconds, and an unchanged answer costs a 304.

// recordsScope is what a records read answers for.
type recordsScope struct {
	forms []string // its table and the tables its records belong to
	dims  []string // the dimensions its fields name and the one it keeps
}

// recordsScopeOf is the scope of a read of scope's table, its parents loaded
// (withParents).
func recordsScopeOf(scope formRecordScope) *recordsScope {
	s := &recordsScope{forms: []string{scope.form.ID}}
	if scope.parents != nil {
		for _, l := range scope.parents.links {
			if l.parent != nil && !slices.Contains(s.forms, l.parent.ID) {
				s.forms = append(s.forms, l.parent.ID)
			}
		}
	}
	if scope.form.KeepsDimensionID != "" {
		s.dims = append(s.dims, scope.form.KeepsDimensionID)
	}
	for _, f := range scope.form.Fields {
		if f.DimensionID != "" && !slices.Contains(s.dims, f.DimensionID) {
			s.dims = append(s.dims, f.DimensionID)
		}
	}
	return s
}

// recordsTagHash is gridTagHash for a records read of formID asking body.
func (h *handler) recordsTagHash(ctx context.Context, act *actor, modelID, formID string, r *http.Request, body []byte, gen int64) string {
	roles := slices.Clone(act.Roles)
	slices.Sort(roles)
	bodySum := sha256.Sum256(body)
	parts := []string{
		"records/1",
		executableTag(),
		strconv.FormatInt(gen, 10),
		strconv.FormatInt(time.Now().UTC().Truncate(readTagBucket).Unix(), 10),
		tenantdb.TenantFrom(ctx),
		act.UserID, act.CustomerID, strings.Join(roles, ","),
		strconv.FormatBool(act.onControl), strconv.FormatBool(act.platformWide),
		modelID, formID, hex.EncodeToString(bodySum[:]),
		r.Header.Get("X-App-Id"), r.Header.Get("X-Model-Id"),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:16])
}

// recordsUnchanged tags a records read and answers a poll 304 when nothing
// it answers for changed since the tag it sends. Returns whether it
// answered, and the tag's hash for keepRecordsScope ("" without a tag).
func (h *handler) recordsUnchanged(w http.ResponseWriter, r *http.Request, act *actor, modelID, formID string, body []byte) (bool, string) {
	if act == nil {
		return false, ""
	}
	ctx := r.Context()
	gen, snap, ok := h.gridTagState(ctx, modelID)
	if !ok {
		return false, ""
	}
	hash := h.recordsTagHash(ctx, act, modelID, formID, r, body, gen)
	w.Header().Set("ETag", gridTag(hash, snap))
	w.Header().Set("Cache-Control", "private, no-store")
	for _, sent := range gridTagsSent(r.Header.Get("If-None-Match")) {
		if sent.hash != hash || sent.recalculating {
			continue
		}
		scope := recordsScopes.get(hash)
		if scope == nil || h.recordsChangedSince(ctx, modelID, scope, sent.snap) {
			break
		}
		w.WriteHeader(http.StatusNotModified)
		return true, hash
	}
	return false, hash
}

// recordsChangedSince reports whether a record of scope's tables, or a
// member of its dimensions, changed in a transaction snap does not see. Any
// doubt is a change.
func (h *handler) recordsChangedSince(ctx context.Context, modelID string, scope *recordsScope, snap string) bool {
	var changed bool
	if err := h.db.For(ctx).QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM runtime.record_change
		               WHERE form_id = ANY($2::uuid[]) AND txid >= pg_snapshot_xmin($1::pg_snapshot)
		                 AND NOT pg_visible_in_snapshot(txid, $1::pg_snapshot))
		    OR EXISTS (SELECT 1 FROM runtime.member_change
		               WHERE model_id = $3::uuid AND dimension_id = ANY($4::uuid[])
		                 AND txid >= pg_snapshot_xmin($1::pg_snapshot) AND NOT pg_visible_in_snapshot(txid, $1::pg_snapshot))`,
		snap, scope.forms, modelID, scope.dims).Scan(&changed); err != nil {
		return true
	}
	return changed
}

// keepRecordsScope keeps a records read's scope for the polls that send its
// tag back.
func keepRecordsScope(hash string, scope *recordsScope) {
	if hash != "" && scope != nil {
		recordsScopes.put(hash, scope)
	}
}

// recordsScopeStore keeps records reads' scopes by their tag's hash
// (gridScopeStore's bound).
type recordsScopeStore struct {
	mu    sync.Mutex
	byTag map[string]*recordsScope
	order []string
}

var recordsScopes = &recordsScopeStore{byTag: map[string]*recordsScope{}}

func (g *recordsScopeStore) get(hash string) *recordsScope {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.byTag[hash]
}

func (g *recordsScopeStore) put(hash string, s *recordsScope) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, had := g.byTag[hash]; !had {
		g.order = append(g.order, hash)
	}
	g.byTag[hash] = s
	for len(g.order) > gridScopeCap {
		delete(g.byTag, g.order[0])
		g.order = g.order[1:]
	}
}
