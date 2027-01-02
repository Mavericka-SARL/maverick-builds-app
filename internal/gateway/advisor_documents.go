package gateway

// Internal documents for the AI Advisor (stage 6, CTX-02, D26, D27):
// strategy, planning methodology, policies a business admin uploads in a
// model's Business context. A document belongs to the workspace and is
// linked to models (several, one copy); who may read it is set on the
// document: everyone who can open a linked model, or only the business roles
// and people it names. Each upload is a version with an effective date; the
// one in effect is the latest whose date has come. Its text is extracted on
// upload (pdf, docx, xlsx, csv, txt, md) and found by PostgreSQL text search
// (no vector database, CTX-04).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/mavericks-engine/mavericks/internal/aiassistant"
	"github.com/mavericks-engine/mavericks/pkg/auditlog"
)

// maxAdvisorDocumentBytes: one upload, the file as sent.
const maxAdvisorDocumentBytes = 10 << 20

type advisorDocVersion struct {
	Version       int    `json:"version"`
	Filename      string `json:"filename"`
	MimeType      string `json:"mime_type"`
	EffectiveFrom string `json:"effective_from"`
	SizeBytes     int    `json:"size_bytes"`
	Truncated     bool   `json:"truncated"`
	CreatedBy     string `json:"created_by"`
	CreatedAt     string `json:"created_at"`
}

type advisorDoc struct {
	ID        string              `json:"id"`
	Title     string              `json:"title"`
	Owner     string              `json:"owner"`
	RoleIDs   []string            `json:"role_ids"`
	UserIDs   []string            `json:"user_ids"`
	ModelIDs  []string            `json:"model_ids"`
	InEffect  int                 `json:"in_effect"`
	Versions  []advisorDocVersion `json:"versions"`
	UpdatedAt string              `json:"updated_at"`
}

// advisorDocuments: GET (the documents linked to model_id, and the
// workspace's others a business admin may link to it; for its business
// admins and developers) or POST (a new document, its first version
// uploaded; business admins) /api/business-admin/documents.
func (h *handler) advisorDocuments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	wsID, _, err := h.baWorkspaceModelFor(ctx, r, r.Method == http.MethodGet)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}
	if r.Method == http.MethodPost {
		act, err := h.resolveActor(ctx, r)
		if err != nil {
			jsonAccessErr(w, err, "resolve actor")
			return
		}
		up, ok := h.readDocumentUpload(w, r)
		if !ok {
			return
		}
		title := strings.TrimSpace(r.FormValue("title"))
		if title == "" {
			title = strings.TrimSuffix(up.filename, ext(up.filename))
		}
		if utf8.RuneCountInString(title) > 200 {
			jsonErr(w, errors.New("the title can be at most 200 characters"), http.StatusBadRequest)
			return
		}
		models, roles, users, err := h.checkDocumentLinks(ctx, wsID, splitIDs(r.FormValue("model_ids")), splitIDs(r.FormValue("role_ids")), splitIDs(r.FormValue("user_ids")))
		if err != nil {
			jsonErr(w, err, http.StatusBadRequest)
			return
		}
		var id string
		err = h.inTx(ctx, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `INSERT INTO service.document (workspace_id, title, owner_id, owner_name, role_ids, user_ids)
				VALUES ($1::uuid, $2, $3::uuid, $4, $5::uuid[], $6::uuid[]) RETURNING id::text`, wsID, title, act.UserID, firstNonEmpty(act.Name, act.Email), roles, users).Scan(&id); err != nil {
				return err
			}
			if err := insertDocVersion(ctx, tx, id, 1, up, act); err != nil {
				return err
			}
			return setDocModels(ctx, tx, id, models)
		})
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.auditDocument(ctx, act, id, "added", map[string]string{"title": title, "version": "1", "effective_from": up.effective,
			"models": strconv.Itoa(len(models)), "roles": strconv.Itoa(len(roles)), "people": strconv.Itoa(len(users))})
	}
	h.answerDocuments(w, r, wsID)
}

// answerDocuments: the documents linked to the model the request names
// (model_id, as a query or form value), and the workspace's others; every
// document of the workspace when it names none.
func (h *handler) answerDocuments(w http.ResponseWriter, r *http.Request, wsID string) {
	ctx := r.Context()
	modelID := r.URL.Query().Get("model_id")
	if modelID == "" {
		modelID = r.FormValue("model_id")
	}
	docs, err := h.listDocuments(ctx, wsID, "")
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	linked, others := docs, []map[string]string{}
	if modelID != "" {
		linked = []advisorDoc{}
		for _, d := range docs {
			if slices.Contains(d.ModelIDs, modelID) {
				linked = append(linked, d)
			} else {
				others = append(others, map[string]string{"id": d.ID, "title": d.Title})
			}
		}
	}
	jsonOK(w, map[string]any{"documents": linked, "others": others, "max_bytes": maxAdvisorDocumentBytes,
		"formats": []string{"pdf", "docx", "xlsx", "csv", "txt", "md"}})
}

// advisorDocument: PATCH (title, models, roles), DELETE, or POST .../versions
// (a new version) /api/business-admin/documents/{id}, for the workspace's
// business admins; GET .../versions/{version}/file downloads one, for its
// business admins and developers.
func (h *handler) advisorDocument(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	download := r.Method == http.MethodGet
	wsID, _, err := h.baWorkspaceModelFor(ctx, r, download)
	if err != nil {
		jsonAccessErr(w, err, "resolve workspace model")
		return
	}
	id := r.PathValue("id")
	var docWS, title string
	if err := h.db.QueryRow(ctx, `SELECT workspace_id::text, title FROM service.document WHERE id = $1::uuid`, id).Scan(&docWS, &title); err != nil || docWS != wsID {
		jsonErr(w, errors.New("document not found"), http.StatusNotFound)
		return
	}
	if download {
		v, _ := strconv.Atoi(r.PathValue("version"))
		var filename, mime string
		var content []byte
		if err := h.db.QueryRow(ctx, `SELECT filename, mime_type, content FROM service.document_version WHERE document_id = $1::uuid AND version = $2`,
			id, v).Scan(&filename, &mime, &content); err != nil {
			jsonErr(w, errors.New("no such version"), http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", firstNonEmpty(mime, "application/octet-stream"))
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(content)
		return
	}
	act, err := h.resolveActor(ctx, r)
	if err != nil {
		jsonAccessErr(w, err, "resolve actor")
		return
	}
	switch {
	case r.Method == http.MethodDelete:
		if _, err := h.db.Exec(ctx, `DELETE FROM service.document WHERE id = $1::uuid`, id); err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.auditDocument(ctx, act, id, "removed", map[string]string{"title": title})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/versions"):
		up, ok := h.readDocumentUpload(w, r)
		if !ok {
			return
		}
		var next int
		err := h.inTx(ctx, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT COALESCE(max(version), 0) + 1 FROM service.document_version WHERE document_id = $1::uuid`, id).Scan(&next); err != nil {
				return err
			}
			if err := insertDocVersion(ctx, tx, id, next, up, act); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE service.document SET updated_at = now() WHERE id = $1::uuid`, id)
			return err
		})
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		h.auditDocument(ctx, act, id, "new_version", map[string]string{"title": title, "version": strconv.Itoa(next), "effective_from": up.effective})
	case r.Method == http.MethodPatch:
		var body struct {
			Title    *string   `json:"title"`
			ModelIDs *[]string `json:"model_ids"`
			RoleIDs  *[]string `json:"role_ids"`
			UserIDs  *[]string `json:"user_ids"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			jsonErr(w, fmt.Errorf("invalid body: %w", err), http.StatusBadRequest)
			return
		}
		if body.Title != nil {
			t := strings.TrimSpace(*body.Title)
			if t == "" || utf8.RuneCountInString(t) > 200 {
				jsonErr(w, errors.New("a title has 1 to 200 characters"), http.StatusBadRequest)
				return
			}
			body.Title = &t
		}
		var models, roles, users []string
		if body.ModelIDs != nil || body.RoleIDs != nil || body.UserIDs != nil {
			mIn, rIn, uIn := []string(nil), []string(nil), []string(nil)
			if body.ModelIDs != nil {
				mIn = *body.ModelIDs
			}
			if body.RoleIDs != nil {
				rIn = *body.RoleIDs
			}
			if body.UserIDs != nil {
				uIn = *body.UserIDs
			}
			if models, roles, users, err = h.checkDocumentLinks(ctx, wsID, mIn, rIn, uIn); err != nil {
				jsonErr(w, err, http.StatusBadRequest)
				return
			}
		}
		err := h.inTx(ctx, func(tx pgx.Tx) error {
			if body.Title != nil {
				if _, err := tx.Exec(ctx, `UPDATE service.document SET title = $2, updated_at = now() WHERE id = $1::uuid`, id, *body.Title); err != nil {
					return err
				}
			}
			if body.RoleIDs != nil {
				if _, err := tx.Exec(ctx, `UPDATE service.document SET role_ids = $2::uuid[], updated_at = now() WHERE id = $1::uuid`, id, roles); err != nil {
					return err
				}
			}
			if body.UserIDs != nil {
				if _, err := tx.Exec(ctx, `UPDATE service.document SET user_ids = $2::uuid[], updated_at = now() WHERE id = $1::uuid`, id, users); err != nil {
					return err
				}
			}
			if body.ModelIDs != nil {
				return setDocModels(ctx, tx, id, models)
			}
			return nil
		})
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		md := map[string]string{"title": firstNonEmpty(ptrString(body.Title), title)}
		if body.ModelIDs != nil {
			md["models"] = strconv.Itoa(len(models))
		}
		if body.RoleIDs != nil {
			md["roles"] = strconv.Itoa(len(roles))
		}
		if body.UserIDs != nil {
			md["people"] = strconv.Itoa(len(users))
		}
		h.auditDocument(ctx, act, id, "changed", md)
	default:
		jsonErr(w, errors.New("method not allowed"), http.StatusMethodNotAllowed)
		return
	}
	h.answerDocuments(w, r, wsID)
}

type documentUpload struct {
	filename, mime, text, effective string
	truncated                       bool
	data                            []byte
}

// readDocumentUpload reads a multipart upload: file, and effective_from
// (YYYY-MM-DD, today when left out); its text extracted.
func (h *handler) readDocumentUpload(w http.ResponseWriter, r *http.Request) (documentUpload, bool) {
	var up documentUpload
	r.Body = http.MaxBytesReader(w, r.Body, maxAdvisorDocumentBytes+1<<20)
	if err := r.ParseMultipartForm(maxAdvisorDocumentBytes + 1<<20); err != nil {
		jsonErr(w, fmt.Errorf("the upload could not be read (at most %d MB): %w", maxAdvisorDocumentBytes>>20, err), http.StatusBadRequest)
		return up, false
	}
	f, fh, err := r.FormFile("file")
	if err != nil {
		jsonErr(w, errors.New("send the document as the form field file"), http.StatusBadRequest)
		return up, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxAdvisorDocumentBytes+1))
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return up, false
	}
	if len(data) > maxAdvisorDocumentBytes {
		jsonErr(w, fmt.Errorf("a document can be at most %d MB", maxAdvisorDocumentBytes>>20), http.StatusBadRequest)
		return up, false
	}
	text, mime, truncated, err := aiassistant.ExtractDocumentText(fh.Filename, data)
	if err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return up, false
	}
	eff := strings.TrimSpace(r.FormValue("effective_from"))
	if eff == "" {
		eff = time.Now().UTC().Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", eff); err != nil {
		jsonErr(w, errors.New("effective_from is a date, YYYY-MM-DD"), http.StatusBadRequest)
		return up, false
	}
	return documentUpload{filename: fh.Filename, mime: mime, text: text, effective: eff, truncated: truncated, data: data}, true
}

func insertDocVersion(ctx context.Context, tx pgx.Tx, docID string, version int, up documentUpload, a *actor) error {
	_, err := tx.Exec(ctx, `INSERT INTO service.document_version
		(document_id, version, filename, mime_type, effective_from, size_bytes, content, text, truncated, created_by, created_by_name)
		VALUES ($1::uuid, $2, $3, $4, $5::date, $6, $7, $8, $9, $10::uuid, $11)`,
		docID, version, up.filename, up.mime, up.effective, len(up.data), up.data, up.text, up.truncated, a.UserID, firstNonEmpty(a.Name, a.Email))
	return err
}

func setDocModels(ctx context.Context, tx pgx.Tx, docID string, models []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM service.document_model WHERE document_id = $1::uuid`, docID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO service.document_model (document_id, model_id)
		SELECT $1::uuid, unnest($2::uuid[]) ON CONFLICT DO NOTHING`, docID, models)
	return err
}

// checkDocumentLinks keeps models of the workspace's applications (of the
// tenant's, for an application of the whole tenant), its business roles and
// its people, and refuses any other.
func (h *handler) checkDocumentLinks(ctx context.Context, wsID string, models, roles, users []string) ([]string, []string, []string, error) {
	if models == nil {
		models = []string{}
	}
	if roles == nil {
		roles = []string{}
	}
	if users == nil {
		users = []string{}
	}
	var badModels, badRoles, badUsers int
	if err := h.db.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM unnest($2::uuid[]) x(id) WHERE NOT EXISTS (
		          SELECT 1 FROM core.model m JOIN core.application a ON a.id = m.application_id
		          JOIN core.workspace ws ON ws.id = $1::uuid
		          WHERE m.id = x.id AND (a.workspace_id = ws.id OR (a.workspace_id IS NULL AND a.customer_id = ws.customer_id)))),
		       (SELECT count(*) FROM unnest($3::uuid[]) x(id) WHERE NOT EXISTS (
		          SELECT 1 FROM identity.business_role br WHERE br.id = x.id AND br.workspace_id = $1::uuid)),
		       (SELECT count(*) FROM unnest($4::uuid[]) x(id) WHERE NOT EXISTS (
		          -- A person of the workspace, as its business admin's list of
		          -- people finds them: a role in it, or one of its business roles.
		          SELECT 1 FROM identity.role_assignment ra WHERE ra.user_id = x.id AND ra.workspace_id = $1::uuid
		          UNION ALL
		          SELECT 1 FROM identity.business_role_member brm JOIN identity.business_role br ON br.id = brm.role_id
		          WHERE brm.user_id = x.id AND br.workspace_id = $1::uuid))`,
		wsID, models, roles, users).Scan(&badModels, &badRoles, &badUsers); err != nil {
		return nil, nil, nil, fmt.Errorf("the models, roles and people named are not ids: %w", err)
	}
	if badModels > 0 {
		return nil, nil, nil, errors.New("a model named is not one of this workspace's")
	}
	if badRoles > 0 {
		return nil, nil, nil, errors.New("a business role named is not one of this workspace's")
	}
	if badUsers > 0 {
		return nil, nil, nil, errors.New("a person named is not one of this workspace's")
	}
	slices.Sort(models)
	slices.Sort(roles)
	slices.Sort(users)
	return slices.Compact(models), slices.Compact(roles), slices.Compact(users), nil
}

// listDocuments is the workspace's documents (one, with id), each with its
// versions and the one in effect today.
func (h *handler) listDocuments(ctx context.Context, wsID, only string) ([]advisorDoc, error) {
	rows, err := h.db.Query(ctx, `
		SELECT d.id::text, d.title, d.owner_name, d.role_ids::text[], d.user_ids::text[],
		       COALESCE((SELECT array_agg(dm.model_id::text ORDER BY dm.model_id) FROM service.document_model dm WHERE dm.document_id = d.id), '{}'),
		       COALESCE((SELECT max(v.version) FROM service.document_version v WHERE v.document_id = d.id AND v.effective_from <= current_date), 0),
		       to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
		FROM service.document d WHERE d.workspace_id = $1::uuid AND ($2 = '' OR d.id::text = $2)
		ORDER BY d.title, d.id`, wsID, only)
	if err != nil {
		return nil, err
	}
	docs := []advisorDoc{}
	for rows.Next() {
		var d advisorDoc
		if err := rows.Scan(&d.ID, &d.Title, &d.Owner, &d.RoleIDs, &d.UserIDs, &d.ModelIDs, &d.InEffect, &d.UpdatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		docs = append(docs, d)
	}
	rows.Close()
	for i := range docs {
		vr, err := h.db.Query(ctx, `SELECT version, filename, mime_type, to_char(effective_from, 'YYYY-MM-DD'), size_bytes, truncated, created_by_name,
			to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"')
			FROM service.document_version WHERE document_id = $1::uuid ORDER BY version DESC`, docs[i].ID)
		if err != nil {
			return nil, err
		}
		docs[i].Versions = []advisorDocVersion{}
		for vr.Next() {
			var v advisorDocVersion
			if err := vr.Scan(&v.Version, &v.Filename, &v.MimeType, &v.EffectiveFrom, &v.SizeBytes, &v.Truncated, &v.CreatedBy, &v.CreatedAt); err != nil {
				vr.Close()
				return nil, err
			}
			docs[i].Versions = append(docs[i].Versions, v)
		}
		vr.Close()
	}
	return docs, nil
}

func (h *handler) auditDocument(ctx context.Context, a *actor, id, action string, md map[string]string) {
	md["action"] = action
	auditlog.Log(ctx, h.db.For(ctx), h.log, auditlog.Fields{
		Category: auditlog.CategoryAdmin, EventType: auditlog.EventAdvisorDocumentChanged,
		ActorUserID: a.UserID, ActorRole: strings.Join(a.Roles, ","),
		ResourceType: "advisor_document", ResourceID: id, Metadata: md,
	})
}

func splitIDs(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func ext(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 {
		return name[i:]
	}
	return ""
}

func ptrString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// inTx runs fn in one transaction of the request's database.
func (h *handler) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := h.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
