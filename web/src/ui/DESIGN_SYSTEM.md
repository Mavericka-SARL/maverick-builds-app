# maverickbuilds.app UI design system

> **Status:** Current frontend UI authority
> **Last verified:** 2026-12-17 (every path, variable, route and identifier it names checked against the code; the target UI proposal's first waves added, see below)
>
> All role consoles use the shared shell, but this is still a migration target,
> not a claim that every screen exposes every context item or contains no local
> styling. `AppPicker` is exported but currently unused; application selection
> remains console-specific.

This package gives the app one shared planning-product language for shell layout, context,
controls, data states, tables, builder panels, and status badges.

## Principles

- Use one shell for all roles.
- Keep planning context visible: application, model, revision, role, and
  live/draft status.
- Use dense tables, tree tables, toolbars, and property panels for operational
  work.
- Use cards only for bounded panels, repeated summary objects, and dashboard
  widgets.
- Keep runtime filters immediate. Keep configuration edits staged with Save and
  Cancel.
- Use Lucide icons for common actions.
- Prefer shared primitives over raw `button`, `input`, `select`, or `textarea`.

## Light and dark themes

Each person picks Light, Dark or System in the account menu
(`src/theme/theme.ts`; Light by default). The choice is saved on their
account (`PATCH /api/me/preferences`, read back in `/api/me`), so it follows
them across devices; the browser keeps a copy only so `index.html` can apply
it before first paint, and the account's value wins once `/api/me` loads. The
choice sets `data-theme` on `<html>`, and `:root[data-theme="dark"]` in
`design-system.css` redefines the colour tokens. That is the only place a dark
colour lives, so:

- Colour comes from a `--color-*` token, never a literal. A hex, `#fff` or
  `white` in a component stays light in the dark theme.
- A fill under `--color-text-inverse` uses a `*-solid` token
  (`--color-brand-solid`, `--color-danger-solid`, `--color-success-solid`,
  `--color-info-solid`, `--color-neutral-solid`), not `--color-brand-600` or
  a status colour. In the dark theme those become light shades for text, and
  white text on them is unreadable.
- Status text on its own tint uses `--color-danger-text` /
  `--color-warning-text`.
- A tenant brand colour gets both sets derived in `branding/brand.ts`.

## Files

- `design-system.css`: tokens and shared classes.
- `Button.tsx` and `IconButton.tsx`: primary, secondary, ghost, and destructive
  commands with standard sizes.
- `Badge.tsx` and `StatusBadge.tsx`: general, status, role, and revision badges.
- `Dialog.tsx`, `ConfirmDialog.tsx`, and `useConfirm.ts`: modal and destructive
  confirmation flows.
- `Drawer.tsx`: right-side details/edit surface.
- `Toast.tsx`, `ToastContext.ts`, and `useToast.ts`: application feedback.
- `Field.tsx`, `TextInput.tsx`, `Select.tsx`, and `FormControls.tsx`: shared form
  controls.
- `Card.tsx`, `Tabs.tsx`, and `Table.tsx`: compact base containers/navigation.
- `EmptyState.tsx`, `LoadingState.tsx`, and `ErrorState.tsx`: standard data
  states.
- `UnsavedChangesBar.tsx`: staged-edit save/discard contract.
- `AppPicker.tsx`: shared application selector contract; exported but not wired
  into the current consoles.
- `AppShell.tsx`: global role-agnostic product shell.
- `SidebarNav.tsx`: grouped navigation; a group header folds its group away (remembered per browser, `mvx.sidebar.foldedGroups`), except in the icon-only rail.
- `ContextBar.tsx`: application/model/revision/status context.
- `PageLayout.tsx`: page and section headers.
- `Toolbar.tsx`: toolbars, filter bars, filter chips.
- `SearchInput.tsx`: search field with icon.
- `SegmentedControl.tsx`: design/preview and mode controls.
- `StatusBadge.tsx`: status, role, and revision badges.
- `DataTable.tsx`: dense tabular data.
- `TreeTable.tsx`: hierarchy tables.
- `FormControls.tsx`: number input, textarea, checkbox, switch.
- `PropertyPanel.tsx`: right-side builder/admin edit panel
  (`mvx-property-panel--floating` variant for panels inside a flex row).
- `SplitPane.tsx`: main plus side-panel layout.
- `InlineAlert.tsx`: info/success/warning/danger callouts.
- `Skeleton.tsx`: loading placeholder.
- `Stepper.tsx`: wizard step indicator (Import Wizard).
- `CommandButton.tsx`: fill-parent action button for dashboard command widgets.
- `NotificationCenter.tsx`: the notification bell and panel in the console header.
- `PageHeader.tsx`: a page's title row with its actions.
- `RichText.tsx`: the small Markdown subset text widgets render, as React elements (no HTML injection).
- `WidgetErrorBoundary.tsx`: isolates one dashboard widget's render error from the rest.
- `PageErrorBoundary.tsx`: the console's page; an error shows on the page (with a reload) instead of blanking the console.
- `useUnsavedGuard.ts`: guards unsaved edits against navigation and tab close.
- `CommandPalette.tsx` and `commandScore.ts`: the command search (Ctrl/Cmd K, and the context
  bar's Search button): an accessible dialog — combobox and listbox, arrows move, Enter opens,
  Escape closes, focus returns to the opener. `router/UnifiedConsole.tsx` gives it every
  sidebar page and the business section's dashboards; nothing else is indexed.
- `tableStyles.ts`: shared inline styles for tables outside `DataTable`.

The target UI proposal of 2026-12-16 is adopted (its drawings left the repository once it was built, 2026-12-17):

- Its visual system ("a quiet system with a clear accent"): the light palette's text #17212f,
  secondary #667085, border #e4e7ec, success #16734b, warning #925b0a, error #b42318, indigo
  focus; a white page and a subtle sidebar; 14px body, sidebar items, tables, controls
  (36px) and KPI labels; sentence-case table headers; neutral badges for metadata; no
  decorative KPI bar — the block at the end of `design-system.css`. Compact tables and the
  planning grid keep their own sizes.
- Page titles 24px and section titles 16px at weight 600 (`--font-size-page-title`,
  `--font-size-section-title`, `--font-weight-title`).
- The context bar reads as a path ("Model / Revision [Live]"): its captions are visually
  hidden, kept for assistive technology. "Search anything" heads the sidebar.
- `TagFilter` (`TagInput.tsx`) shows chips up to four tags, one select past them.
- The sidebar starts at 248px; a width the person saved is kept.
- `AppShell` takes `shortcutGroups`: the person's favorite and recent dashboards
  (`shell/shortcuts.ts`, kept in this browser per person and tenant), in a navigation of
  their own, "Shortcuts", above the Primary one. On the Dashboards page the dashboard on
  screen is not listed as recent.
- Below 768px the sidebar is a menu (`mvx-app-shell__menu`, the drawer
  `mvx-app-shell__drawer`); at 900px and below the context bar wraps.
- `--color-backdrop` is the overlay behind a modal in both themes.
- The dashboard builder inserts a widget through `consoles/developer/InsertWidgetMenu.tsx`.
- Developer › Metrics edits a metric in a side panel beside the list
  (`mvx-metric-inspector`, an `aside` named "Edit metric"; Save and Cancel at its foot,
  Escape closes it, focus goes back to the row's Edit button). Below 1200px it is a drawer
  from the right.
- Developer › Models is a revision tree (`mvx-revision-tree`): one table per
  application, "Model / revision · Status · Created · Actions", a row per model and its
  revisions indented under it. Live and Working are separate labels; a row says who works in
  it; "Open" makes a revision the working one. "Find a model or revision" filters it. The
  business Models page keeps the card styles of the same `mvx-admin-*` classes.
- User › Workflow's Inbox is a queue (`mvx-queue`): the tasks in a list ("Tasks"), the
  selected one beside it (a region "Selected task": what needs a decision, the submitted
  information, the comment, the decision). A decision is confirmed by name; a failed one
  stays beside the task with its comment. Below 1200px the task is a drawer.
- The AI Developer's plan, its decisions and earlier plans sit in a column beside the chat
  (`mvx-ai-plan`, "Plan": where it writes, its state, its stages). The page is a size
  container: below 900px of page the plan is a drawer opened from the session line.
  "Hide the plan" folds the column to a rail (`mvx-ai-plan-rail`, remembered in this
  browser), as "Hide the sessions panel" folds the Sessions column. The scheme of the
  model a plan builds is the **Model Map**; Developer › Model Map ("Dependency Graph" until
  2026-12-17) draws the model as it is in the same scheme on its Map tab, the metric graph
  on its Metric dependencies tab. Both tabs have one toolbar (`GraphToolbar`, owner
  2026-12-18): find, centre the selection, zoom, and only what the selection connects to.
- Sidebar order and names (owner, 2026-12-17): Developer opens with **Models** (the revision
  tree, "Developer Models" before), then AI Developer; the User group opens with **My models**
  (Business Admin's model list for someone without the user role too), then Dashboards. The
  former names stay aliases, so the search and page links written with them still find them.
- User › Dashboards: the open dashboard's "Add to favorites" sits at the end of the tabs
  row (`mvx-dash-tabs-row`). Each segment of a dashboard is as wide as its own widgets, and
  "More to the right" shows only when more than 24px passes the edge.
- `UnsavedChangesBar` reads "Unsaved changes: N" with Discard and Save changes (Retry after a
  failure, the edits kept); `sticky` keeps it at the top of the screen, above the canvas (the dashboard
  builder). The builder's widget panel is titled with the widget, "Chart properties" under it.
- Leaving a changed screen: `useUnsavedGuard(isDirty, { save, what })` also registers with
  `shell/leaveGuard.ts`, and the console asks before changing page (`LeaveDialog`): Keep
  editing, Discard and leave, Save and leave — it leaves only after a save that succeeded.
- `LoadingState` holds the content's place with placeholder lines; `EmptyState` takes a
  first-use `title`, `icon` and action; `ErrorState` is an alert with a title and Retry.
- Planning grid: calculated cells neutral (normal weight and colour), totals weight 600,
  tabular figures; a withheld value shows a lock before its dash; the legend names "—" (no
  value) and, when present, values not shown to the person.
- Below 1200px a floating property panel (the builder's widget properties, a grid's pivot
  panel) is a drawer from the right.

Shared class groups in `design-system.css` beyond component styles:

- `mvx-admin-*`: tenant/application/model/revision object cards and inline forms.
- `mvx-wf-*`: workflow instance steps and pending-action areas.
- `mvx-cell-*` / `mvx-grid-status-*`: planning grid cell states
  (editable/active, readonly, aggregate, calc, empty) and writeback status.
- `mvx-pivot-*`: pivot panel drop zones and draggable chips.
- `mvx-widget__*` / `mvx-kpi__*`: dashboard widget chrome and KPI layout.
- `mvx-chat-*`: AI assistant message bubbles.
- `mvx-stepper*` / `mvx-dropzone*`: wizard step indicator and file drop zone.
- `mvx-source-tile*`: integration source picker tiles.
- `mvx-context-banner`: brand/warning banner naming the active app/revision.
- `mvx-prop-section`: uppercase section label inside property panels.
- `mvx-tree-toggle`: expand/collapse chevron in tree tables.

## Regression gates

`web/e2e/ux-gates.spec.ts` checks role shells at 1440/1280/768 viewports, no
horizontal overflow in selected states, visible focus, an accessible confirm
flow, shared grid cell state classes, import stepper/dropzone, selected AI
states, and per-file hard-coded-color budgets. These mocked dev-mode checks do
not cover every console tab, real Keycloak, or full database workflows.

Chart series colours are the `--color-chart-1..10` tokens (`chartTypes.ts`),
so they follow the theme like everything else. Existing console files also have temporary numerical color budgets so the gate prevents
regression while legacy styles are migrated; a passing budget does not make
those colors design-system tokens. Lower budgets as files are cleaned and do
not raise them without review.

## Example Shell

```tsx
<AppShell
  brand={<BrandMark />}
  navGroups={[
    { label: "User", items: [{ id: "dashboards", label: "Dashboards" }] },
    { label: "Developer", items: [{ id: "metrics", label: "Metrics" }] },
  ]}
  activeNavId="dashboards"
  contextItems={[
    { id: "app", label: "Application", value: "Planning" },
    { id: "revision", label: "Revision", value: "FY2026 Budget", tone: "draft" },
  ]}
>
  <PageLayout title="Dashboards" actions={<Button variant="primary">Create</Button>}>
    ...
  </PageLayout>
</AppShell>
```

## Migration Rule

When a console is touched, migrate repeated local UI first:

1. Sidebar to `AppShell` and `SidebarNav`.
2. Page title/actions to `PageLayout`.
3. Filters/search/actions to `Toolbar`, `SearchInput`, and `FilterChip`.
4. Lists to `DataTable` or `TreeTable`.
5. Edit/details areas to `Drawer`, `Dialog`, or `PropertyPanel`.
6. Status text and role labels to `StatusBadge`, `RoleBadge`, or
   `RevisionBadge`.

Avoid adding new hard-coded colors or one-off button/input styles in console
files.
