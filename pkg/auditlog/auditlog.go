// Package auditlog is the single write path for audit.audit_event, used by
// internal/gateway (HTTP handlers) and internal/workflow (the scheduler,
// which has no HTTP-request-scoped actor). It replaces two prior
// independent, ad hoc INSERT call sites with one shared helper and a fixed
// vocabulary of event types.
package auditlog

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/rs/zerolog"
)

type Category string

const (
	CategoryAuth         Category = "auth"
	CategoryDataChange   Category = "data_change"
	CategoryModelChange  Category = "model_change"
	CategoryPolicyChange Category = "policy_change"
	CategoryAdmin        Category = "admin"
	CategoryAIAssistant  Category = "ai_assistant"
)

type EventType string

// Naming convention: "<resource>.<verb_past_tense>[_<qualifier>]". This
// block is the fixed vocabulary of event types — no inline string literals
// at call sites.
const (
	// Pre-existing, carried over unchanged from the old per-handler
	// logAudit call sites (same string values, so replacing those call
	// sites with auditlog.Log is behavior-preserving).
	EventModelExported     EventType = "model.exported"
	EventModelImported     EventType = "model.imported"
	EventRevisionCreated   EventType = "revision.created"
	EventRevisionActivated EventType = "revision.activated"
	EventRevisionDeleted   EventType = "revision.deleted"
	// Every calculated metric of a revision recalculated on a developer's
	// request.
	EventRevisionRecalculated EventType = "revision.recalculated"
	EventCellWritten          EventType = "cell.written"
	// A batch of cells written at once (POST /api/cells/batch): one event
	// for the batch, not one per cell.
	EventCellsWritten           EventType = "cells.written"
	EventTaskCompleted          EventType = "task.completed"
	EventWorkflowSubmitted      EventType = "workflow.submitted"
	EventMetricCreated          EventType = "metric.created"
	EventDimensionCreated       EventType = "dimension.created"
	EventWidgetCreated          EventType = "widget.created"
	EventRoleCreated            EventType = "role.created"
	EventRoleUpdated            EventType = "role.updated"
	EventRoleDeleted            EventType = "role.deleted"
	EventUserAccessRulesUpdated EventType = "user.access_rules_updated"
	EventRoleAccessRulesUpdated EventType = "business_role.access_rules_updated"

	EventAutomationRuleScheduledMisfireSkipped EventType = "automation_rule.scheduled_misfire_skipped"
	EventAutomationRuleScheduledFireFailed     EventType = "automation_rule.scheduled_fire_failed"
	EventAutomationRuleScheduledFire           EventType = "automation_rule.scheduled_fire"

	// Batch 1 — Platform Admin (/api/admin/...). The single biggest
	// pre-existing coverage gap: tenant/application/model/revision/user
	// management was entirely unlogged.
	EventTenantCreated EventType = "tenant.created"
	EventTenantUpdated EventType = "tenant.updated"
	// A tenant that created itself through public sign-up, and a change
	// to the plan catalog (internal/plan).
	EventTenantSignedUp EventType = "tenant.signed_up"
	EventPlanUpdated    EventType = "plan.updated"
	// A license key a platform administrator installed or removed under
	// Platform › License.
	EventLicenseInstalled EventType = "license.installed"
	EventLicenseRemoved   EventType = "license.removed"
	// Outbound notification delivery: which channels a tenant sends on, and
	// an administrator proving the relay works by mailing themselves.
	EventNotificationSettingsUpdated EventType = "notification.settings_updated"
	// EventSecurityCheckConfirmed: a person confirmed something on the
	// Security check page that only a person can verify.
	EventSecurityCheckConfirmed EventType = "security_check.confirmed"
	// EventSecurityReportDownloaded: an administrator downloaded the
	// Security check as a report (docs/SECURITY_CHECK.md).
	EventSecurityReportDownloaded EventType = "security_check.report"
	// EventTenantAIPolicyUpdated: a tenant's AI switch was set: on, off, or
	// only through chosen providers (docs/AI_KEYS.md).
	EventTenantAIPolicyUpdated EventType = "tenant_ai_policy.updated"
	// EventSignInPolicyUpdated: two-step sign-in required, or no longer, of
	// a tenant's people or (no tenant) everyone on the installation.
	EventSignInPolicyUpdated EventType = "sign_in_policy.updated"
	// EventTwoStepReset: an administrator removed a person's authenticator
	// apps and passkeys (a lost phone); the metadata says how many.
	EventTwoStepReset EventType = "identity.two_step_reset"
	// EventSecurityAlertsUpdated: whether failed checks are e-mailed too.
	EventSecurityAlertsUpdated EventType = "security_alerts.updated"
	EventNotificationTestSent  EventType = "notification.test_sent"
	// Whether people may change grid data from a chat connection
	// (ChatGPT, Claude) in a tenant.
	EventConnectorSettingsUpdated EventType = "connector.settings_updated"
	// Typed values cleared in bulk: a grid's input metrics or a metric's,
	// possibly under chosen members (the count and filter in metadata).
	EventValuesCleared EventType = "values.cleared"
	// A grid's input metrics filled with sample values.
	EventValuesGenerated EventType = "values.generated"
	// A person's API token for scripts, made or revoked (the token itself is
	// never logged).
	EventAPITokenCreated EventType = "api_token.created"
	EventAPITokenRevoked EventType = "api_token.revoked"
	// EventConnectorDisconnected: a person ended a chat host's connection
	// from the console (O043): its consent and offline tokens revoked.
	EventConnectorDisconnected EventType = "connector.disconnected"
	// EventGettingStartedAdded: an administrator added the Getting started
	// application to a tenant that had none (O141).
	EventGettingStartedAdded EventType = "tenant.getting_started_added"
	EventTenantDeleted       EventType = "tenant.deleted"
	EventApplicationCreated  EventType = "application.created"
	EventApplicationUpdated  EventType = "application.updated"
	EventApplicationDeleted  EventType = "application.deleted"
	EventModelCreated        EventType = "model.created"
	EventModelUpdated        EventType = "model.updated"
	// EventModelActiveRevisionSet is deliberately distinct from
	// EventRevisionActivated (the developer-console path): both flip a
	// model's active revision, but through different UIs/roles, and should
	// stay independently auditable rather than collapsing into one event.
	EventModelActiveRevisionSet EventType = "model.active_revision_set"
	EventModelDeleted           EventType = "model.deleted"
	// EventRevisionUpdated is new — the developer-console revision path has
	// no PATCH today, only admin's does.
	EventRevisionUpdated        EventType = "revision.updated"
	EventUserCreated            EventType = "user.created"
	EventUserUpdated            EventType = "user.updated"
	EventUserDeleted            EventType = "user.deleted"
	EventUserRoleGranted        EventType = "user.role_granted"
	EventUserRoleRevoked        EventType = "user.role_revoked"
	EventUserAppAccessGranted   EventType = "user.app_access_granted"
	EventUserAppAccessRevoked   EventType = "user.app_access_revoked"
	EventUserModelAccessGranted EventType = "user.model_access_granted"
	EventUserModelAccessRevoked EventType = "user.model_access_revoked"
	// A person's every grant in one tenant taken away, the account left;
	// recorded as user.role_revoked (action=removed_from_tenant) until 2026-10.
	EventUserRemovedFromTenant EventType = "user.removed_from_tenant"
	// An account suspended (it cannot sign in) or let sign in again by an
	// administrator, its roles and data kept (2026-10-26).
	EventUserDisabled EventType = "user.disabled"
	EventUserEnabled  EventType = "user.enabled"
	// An invitation of an existing account refused (metadata refused: why);
	// recorded as user.role_granted (granted=false) until 2026-10.
	EventUserInvitationRefused EventType = "user.invitation_refused"

	// Batch 2 — Business Admin (/api/business-admin/roles/...). role.created/
	// updated/deleted already existed; these close the remaining gaps in the
	// same handler family.
	EventRoleDashboardsUpdated EventType = "role.dashboards_updated"
	EventRoleMemberAdded       EventType = "role.member_added"
	EventRoleMemberRemoved     EventType = "role.member_removed"

	// Batch 3 — Developer Console, model-authoring surfaces
	// (/api/developer/{metrics,dimensions,grids,folders,dashboards}/...).
	// Dimension member/property sub-action edits fold into
	// EventDimensionUpdated with a metadata discriminator rather than
	// getting their own constants — they're not independently
	// security-sensitive the way e.g. workflow publish/archive is.
	EventMetricUpdated    EventType = "metric.updated"
	EventMetricDeleted    EventType = "metric.deleted"
	EventDimensionUpdated EventType = "dimension.updated"
	EventDimensionDeleted EventType = "dimension.deleted"
	// EventDimensionMembersReordered: a developer set the order of one
	// level of a dimension's members (PUT .../members/order). Its own type,
	// not a dimension.updated sub-action: the metadata carries the parent
	// and the whole new order, which no other member edit has.
	EventDimensionMembersReordered EventType = "dimension.members_reordered"

	EventGridCreated      EventType = "grid.created"
	EventGridUpdated      EventType = "grid.updated"
	EventGridDeleted      EventType = "grid.deleted"
	EventFolderCreated    EventType = "folder.created"
	EventFolderUpdated    EventType = "folder.updated"
	EventFolderDeleted    EventType = "folder.deleted"
	EventDashboardCreated EventType = "dashboard.created"
	EventDashboardUpdated EventType = "dashboard.updated"
	EventDashboardDeleted EventType = "dashboard.deleted"
	// EventDashboardsReordered: a developer set the order of a revision's
	// dashboards (PUT /api/developer/dashboards/order); the metadata carries
	// the whole new order.
	EventDashboardsReordered EventType = "dashboard.reordered"
	// EventDashboardArranged: a developer laid a dashboard's widgets out in
	// rows (POST /api/developer/dashboards/{id}/arrange); the metadata
	// carries the rows.
	EventDashboardArranged EventType = "dashboard.arranged"
	EventWidgetUpdated     EventType = "widget.updated"
	EventWidgetDeleted     EventType = "widget.deleted"

	// Batch 4 — Developer Console, workflow-authoring + integration +
	// migration surfaces. EventWorkflowPublished/Archived are deliberately
	// distinct from EventWorkflowDefUpdated — publish/archive are the
	// security-sensitive "revision promotion" case the backlog item calls
	// out by name, not routine edits.
	EventWorkflowDefCreated EventType = "workflow_def.created"
	EventWorkflowDefUpdated EventType = "workflow_def.updated"
	EventWorkflowDefDeleted EventType = "workflow_def.deleted"
	EventWorkflowPublished  EventType = "workflow_def.published"
	EventWorkflowArchived   EventType = "workflow_def.archived"
	EventIntegrationCreated EventType = "integration.created"
	EventIntegrationUpdated EventType = "integration.updated"
	EventIntegrationDeleted EventType = "integration.deleted"
	EventIntegrationRun     EventType = "integration.run"
	// EventIntegrationSwitched: one side's switch of a model link (metadata
	// side = source | target, enabled).
	EventIntegrationSwitched       EventType = "integration.switched"
	EventFormIntegrationCreated    EventType = "form_integration.created"
	EventFormIntegrationUpdated    EventType = "form_integration.updated"
	EventFormIntegrationDeleted    EventType = "form_integration.deleted"
	EventFormIntegrationBackfilled EventType = "form_integration.backfilled"

	// Batch 5 — AI Assistant (/api/ai/...), first real use of
	// CategoryAIAssistant. Audited at session/document/proposal granularity,
	// not per chat message — logging every turn would flood the 200-row-
	// capped admin audit view with conversational noise without adding a
	// security-relevant signal; session lifecycle, document access, and
	// proposal confirm/reject (actual model mutations) are the
	// security-sensitive decisions here. EventAIProposalConfirmed is kept
	// distinct from EventAIDraftPromoted — "confirmed a proposal" and "took
	// the session's draft as the working revision" are two separate actions
	// even when they happen in the same user flow. Neither activates a
	// revision: that is EventRevisionActivated, the developer's own step.
	EventAISessionDeleted    EventType = "ai_session.deleted"
	EventAISessionRestored   EventType = "ai_session.restored"
	EventAIDocumentUploaded  EventType = "ai_document.uploaded"
	EventAIDocumentDeleted   EventType = "ai_document.deleted"
	EventAIProposalConfirmed EventType = "ai_proposal.confirmed"
	EventAIProposalRejected  EventType = "ai_proposal.rejected"
	EventAIDraftPromoted     EventType = "ai_draft.promoted"
	// A plan of another session attached to a session; with its
	// attachments, documents are copied between the two sessions.
	EventAIPlanAttached    EventType = "ai_plan.attached"
	EventAISettingsUpdated EventType = "ai_settings.updated"
	EventAISettingsTested  EventType = "ai_settings.tested"
	// Tenant-level AI key (enterprise). Separate from the per-user events
	// above: one names a developer changing their own key, these name a
	// tenant admin changing the key every developer in the tenant then uses.
	EventTenantAISettingsUpdated EventType = "ai_settings.tenant_updated"
	EventTenantAIKeyCleared      EventType = "ai_settings.tenant_cleared"
	// A tenant's own credential for an external system (core.tenant_credential):
	// stored, tested, or removed.
	EventTenantCredentialUpdated EventType = "tenant_credential.updated" //nolint:gosec // an event name
	EventTenantCredentialTested  EventType = "tenant_credential.tested"  //nolint:gosec // an event name
	EventTenantCredentialDeleted EventType = "tenant_credential.deleted" //nolint:gosec // an event name
	// Enterprise identity: a tenant's own sign-in provider and the tokens
	// that let its directory provision users.
	EventSSOProviderUpdated EventType = "sso.provider_updated"
	EventSSOProviderRemoved EventType = "sso.provider_removed"
	EventSSOUserProvisioned EventType = "sso.user_provisioned"
	EventScimTokenIssued    EventType = "scim.token_issued"  //nolint:gosec // an event name
	EventScimTokenRevoked   EventType = "scim.token_revoked" //nolint:gosec // an event name
	// The audit log's own events: an export is itself something to answer
	// for, and so is changing how long the record is kept.
	EventAuditExported         EventType = "audit.exported"
	EventAuditRetentionUpdated EventType = "audit.retention_updated"
	// White-labelling: the tenant's own look on the console and its mail.
	EventBrandingUpdated EventType = "branding.updated"
	EventBrandingRemoved EventType = "branding.removed"

	// Batch 6 — Workflow runtime (/api/workflow/instances/...).
	// EventWorkflowInstanceStarted covers direct starts; EventWorkflowSubmitted
	// (pre-existing) already covers form-submission-triggered starts.
	EventWorkflowInstanceStarted          EventType = "workflow_instance.started"
	EventWorkflowInstanceStatusOverridden EventType = "workflow_instance.status_overridden"
	// A running instance stopped by a developer or business admin
	// (workflow.Store.CancelInstance), with its reason.
	EventWorkflowInstanceCancelled EventType = "workflow_instance.cancelled"
	EventWorkflowInstanceReopened  EventType = "workflow_instance.reopened"

	// Batch 7 — Forms / CRUD app (/api/forms/..., /api/records/...).
	EventFormCreated       EventType = "form.created"
	EventFormUpdated       EventType = "form.updated"
	EventFormDeleted       EventType = "form.deleted"
	EventFormImported      EventType = "form.imported"
	EventFormSynced        EventType = "form.synced"
	EventFormRecordCreated EventType = "form_record.created"
	EventRecordUpdated     EventType = "form_record.updated"
	EventRecordDeleted     EventType = "form_record.deleted"

	// Batch 8 — Automation (/api/automation/...). EventAutomationRuleTriggeredManually
	// is deliberately distinct from the scheduler's own
	// EventAutomationRuleScheduledFire, so manual vs. scheduled firing stay
	// independently auditable.
	EventAutomationRuleCreated           EventType = "automation_rule.created"
	EventAutomationRuleUpdated           EventType = "automation_rule.updated"
	EventAutomationRuleDeleted           EventType = "automation_rule.deleted"
	EventAutomationRuleTriggeredManually EventType = "automation_rule.triggered_manually"

	// The Forecasting Engine's methods, per model (stage 3-4 of
	// docs/ADVISOR_FORECASTING_PLAN.md): a method turned on or off, or
	// pinned to a version. Its metadata keeps the setting before and after,
	// and the revision live when it changed.
	EventForecastMethodChanged EventType = "forecast_method.changed"
	// A tenant's own limits on its open jobs of a service (per person, per
	// tenant), set by its tenant admin; metadata keeps before and after.
	EventServiceJobLimitsChanged EventType = "service_job_limits.changed"
	// A remote method registered, changed, tested, retired or restored
	// (stage 5c); metadata: action, method id, provider, endpoint host and
	// version, never the credential.
	EventRemoteMethodChanged EventType = "remote_method.changed"
	// A custom method registered, changed, tested, retired or restored
	// (stage 5d); metadata: action, method id, version and the code's digest.
	EventCustomMethodChanged EventType = "custom_method.changed"
	// Business context for the AI Advisor (stage 6): a model's or business
	// role's description changed (metadata: the lengths before and after;
	// the text is kept in service.description_log); an internal document
	// added, changed, given a new version or removed; the Advisor's key or
	// its action policy changed.
	EventDescriptionChanged         EventType = "description.changed"
	EventAdvisorDocumentChanged     EventType = "advisor_document.changed"
	EventAdvisorKeyChanged          EventType = "advisor_key.changed"
	EventAdvisorActionPolicyChanged EventType = "advisor_action_policy.changed"
	// A model's AI Advisor settings changed (its chat turned on or off); a
	// proposal of the Advisor was approved, rejected or applied (stage 7).
	EventAdvisorSettingsChanged EventType = "advisor_settings.changed"
	EventAdvisorProposalDecided EventType = "advisor_proposal.decided"
	// A developer added an AI Advisor insight by hand, corrected one,
	// withdrew or restored one, or sent its notification (stage 9, D31).
	EventAdvisorInsightAdded     EventType = "advisor_insight.added"
	EventAdvisorInsightCorrected EventType = "advisor_insight.corrected"
	EventAdvisorInsightWithdrawn EventType = "advisor_insight.withdrawn"
	EventAdvisorInsightRestored  EventType = "advisor_insight.restored"
	EventAdvisorInsightNotified  EventType = "advisor_insight.notified"

	// Batch 9 — Import (/api/import/...). Closes the last audit-coverage
	// gap identified in the original mutation inventory.
	EventImportUploaded   EventType = "import.uploaded"
	EventImportJobDeleted EventType = "import.job_deleted"
)

// Fields is one audit event. ActorUserID, ActorRole, ApplicationID, and
// RevisionID are all optional ("" -> NULL / not attributed); which ones are
// meaningful depends on the event — e.g. a scheduler-fired event has no
// actor, and a tenant/user-management event has no revision.
type viaKey struct{}

// WithVia marks ctx's request as made through a credential other than a
// person's own sign-in — an API token — so every event Log writes for it
// says so in its metadata ("via"): an audit trail that showed the person
// alone could not tell their clicks from their script's.
func WithVia(ctx context.Context, via string) context.Context {
	return context.WithValue(ctx, viaKey{}, via)
}

type Fields struct {
	Category      Category
	EventType     EventType
	ActorUserID   string
	ActorRole     string
	ApplicationID string
	ResourceType  string
	ResourceID    string
	RevisionID    string
	Metadata      map[string]string
}

// nullableArgs isolates the ""->nil conversion as a pure function so it's
// unit-testable without a database.
func nullableArgs(f Fields) (actor, application, revision *string) {
	if f.ActorUserID != "" {
		actor = &f.ActorUserID
	}
	if f.ApplicationID != "" {
		application = &f.ApplicationID
	}
	if f.RevisionID != "" {
		revision = &f.RevisionID
	}
	return actor, application, revision
}

// Log writes one audit.audit_event row synchronously in the caller's
// goroutine — every prior call site behaved this way, and tests assert on
// the row immediately after the triggering call returns. A write failure is
// logged (unlike the old logAudit, which silently swallowed it) but never
// returned: audit logging must never fail the primary response.
// Execer is what Log writes through: a pool, or a transaction the row
// should share the fate of.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func Log(ctx context.Context, pool Execer, log zerolog.Logger, f Fields) {
	if err := Write(ctx, pool, f); err != nil {
		log.Warn().Err(err).Str("event_type", string(f.EventType)).Str("resource_id", f.ResourceID).Msg("audit log write failed")
	}
}

// Write writes one audit.audit_event row through exec and returns its
// error. Given the transaction of the change it records, the row and the
// change commit together or not at all, and the caller refuses the change
// when the row cannot be written: a security-sensitive change (a role, a
// grant, an account's state) is never left without its record by a crash
// between the change's commit and the log's (O217). Log is Write for the
// changes whose record may be lost.
func Write(ctx context.Context, exec Execer, f Fields) error {
	if f.Metadata == nil {
		// A nil map marshals to the JSON scalar null; every reader expects an
		// object, and exports render null as the word "null".
		f.Metadata = map[string]string{}
	}
	if via, ok := ctx.Value(viaKey{}).(string); ok && via != "" {
		if _, set := f.Metadata["via"]; !set {
			md := make(map[string]string, len(f.Metadata)+1)
			for k, v := range f.Metadata {
				md[k] = v
			}
			md["via"] = via
			f.Metadata = md
		}
	}
	metaJSON, err := json.Marshal(f.Metadata)
	if err != nil {
		return fmt.Errorf("audit metadata: %w", err)
	}
	actorArg, appArg, revArg := nullableArgs(f)
	_, err = exec.Exec(ctx, `
		INSERT INTO audit.audit_event
		    (category, event_type, actor_user_id, actor_role, application_id,
		     resource_type, resource_id, metadata, revision_id)
		VALUES ($9, $1, $2::uuid, $3, $4::uuid, $5, $6, $7, $8::uuid)
	`, string(f.EventType), actorArg, f.ActorRole, appArg, f.ResourceType, f.ResourceID, metaJSON, revArg, string(f.Category))
	if err != nil {
		return fmt.Errorf("audit %s: %w", f.EventType, err)
	}
	return nil
}
