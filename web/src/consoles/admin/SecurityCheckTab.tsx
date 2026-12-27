import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Download, Printer, RefreshCw } from "lucide-react";
import { api, type SecurityCheckPage, type SecurityCheckRow } from "../../api/client";
import { useAuth } from "../../auth/useAuth";
import { FeatureGate } from "../../license/FeatureGate";
import { downloadBlob } from "../business/blobUtils";
import { Button, Card, Dialog, ErrorState, Field, InlineAlert, LoadingState, StatusBadge, TextInput, Txt } from "../../ui";
import type { DesignTone } from "../../ui/types";

const STATUS: Record<SecurityCheckRow["status"], { label: string; tone: DesignTone }> = {
  failed: { label: "Failed", tone: "danger" },
  attention: { label: "Needs attention", tone: "warning" },
  confirm: { label: "Needs confirmation", tone: "info" },
  passed: { label: "Passed", tone: "success" },
  not_applicable: { label: "Not applicable", tone: "neutral" },
};
const RISK: Record<SecurityCheckRow["risk"], string> = { high: "High risk", medium: "Medium risk", low: "Low risk" };
/** The administration pages a check can lead to (the server names the tab). */
const PAGES: Record<string, string> = { users: "Users", sso: "Single sign-on", "ai-keys": "AI keys", audit: "Audit Log" };
/** Checks the reader can also put right for their own account, on the sign-in service's page. */
const OWN_ACCOUNT: Record<string, string> = { two_step: "Your two-step sign-in" };
const SHOWN = 5;

const when = (iso: string) => new Date(iso).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
const todayIso = () => new Date().toLocaleDateString("sv-SE"); // yyyy-mm-dd, here

/**
 * Admin › Security check: what is open, unused or unconfirmed, what needs
 * doing first, and where to do it. Opening the page runs the checks. A tenant's
 * administrators see their tenant's; a platform administrator the
 * installation's, or a tenant's chosen above (docs/SECURITY_CHECK.md).
 */
export function SecurityCheckTab({ openTab }: { openTab: (tab: string) => void }) {
  const qc = useQueryClient();
  const { data, isLoading, isFetching, error, refetch } = useQuery({ queryKey: ["security-check"], queryFn: api.getSecurityCheck });
  const [confirming, setConfirming] = useState<SecurityCheckRow | null>(null);
  if (isLoading) return <LoadingState label="Running the checks…" />;
  if (error || !data) return <ErrorState title="The checks could not run" message={(error as Error)?.message ?? ""} onRetry={() => { void refetch(); }} />;

  const count = (s: SecurityCheckRow["status"]) => data.checks.filter(c => c.status === s).length;
  const open = count("failed") + count("attention") + count("confirm");
  return (
    <div className="mvx-admin-stack" data-testid="security-check">
      <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: 12 }}>
        <strong style={{ fontSize: 15 }}>
          <Txt>{open === 0 ? "Nothing to do" : open === 1 ? "1 thing to look at" : `${open} things to look at`}</Txt>
        </strong>
        <span className="mvx-admin-muted"><Txt>{`${count("passed")} of ${data.checks.length - count("not_applicable")} checks passed · ${when(data.checked_at)}`}</Txt></span>
        <span style={{ marginLeft: "auto", display: "inline-flex", flexWrap: "wrap", alignItems: "center", gap: 8 }}>
          <FeatureGate feature="security_report" fallback={<span className="mvx-admin-muted"><Txt>The report to hand over is part of the Enterprise Edition</Txt></span>}>
            <ReportButtons />
          </FeatureGate>
          <Button size="sm" variant="secondary" leadingIcon={<RefreshCw size={13} />} loading={isFetching} loadingLabel="Checking…" onClick={() => { void refetch(); }}>
            Check again
          </Button>
        </span>
      </div>
      <FailedChecksByEmail />
      {data.checks.map(c => <CheckRow key={c.key} check={c} openTab={openTab} onConfirm={() => setConfirming(c)} />)}
      {data.scope === "tenant" && <Responsibility page={data} />}
      {confirming && (
        <ConfirmCheckDialog
          check={confirming}
          onClose={() => setConfirming(null)}
          onDone={(page) => { qc.setQueryData(["security-check"], page); setConfirming(null); }}
        />
      )}
    </div>
  );
}

/** Whether a check that starts to fail is e-mailed too, whatever the
 *  tenant chose for e-mail: off until an administrator asks for it. */
function FailedChecksByEmail() {
  const qc = useQueryClient();
  const { data } = useQuery({ queryKey: ["security-alerts"], queryFn: api.getSecurityAlerts });
  const save = useMutation({
    mutationFn: (on: boolean) => api.updateSecurityAlerts({ failed_checks_by_email: on }),
    onSuccess: (s) => qc.setQueryData(["security-alerts"], s),
  });
  if (!data) return null;
  return (
    <div>
      <label style={{ display: "inline-flex", alignItems: "center", gap: 8 }}>
        <input
          type="checkbox"
          checked={data.failed_checks_by_email}
          disabled={save.isPending}
          onChange={(e) => save.mutate(e.target.checked)}
        />
        <Txt>E-mail the administrators when a check starts to fail, whatever is chosen for e-mail</Txt>
      </label>
      {save.error && <div style={{ marginTop: 8 }}><InlineAlert tone="danger"><Txt>{(save.error as Error).message.replace(/^\d+: /, "")}</Txt></InlineAlert></div>}
    </div>
  );
}

/** The checks as a dated report: a CSV, or a page to print or save as PDF. */
function ReportButtons() {
  const [busy, setBusy] = useState<"csv" | "html" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const get = async (format: "csv" | "html") => {
    // The page opens in a tab of its own, opened while the click still
    // counts (a tab opened after the download would be blocked as a pop-up).
    const tab = format === "html" ? window.open("", "_blank") : null;
    setBusy(format);
    setError(null);
    try {
      const { blob, filename } = await api.downloadSecurityReport(format);
      if (tab) {
        tab.opener = null;
        const url = URL.createObjectURL(blob);
        tab.location.href = url;
        window.setTimeout(() => URL.revokeObjectURL(url), 60_000);
      } else {
        downloadBlob(blob, filename);
      }
    } catch (e) {
      tab?.close();
      setError(e instanceof Error ? e.message : "The report could not be made");
    } finally {
      setBusy(null);
    }
  };
  return (
    <>
      <Button size="sm" variant="secondary" leadingIcon={<Download size={13} />} loading={busy === "csv"} loadingLabel="Preparing…" onClick={() => { void get("csv"); }}>
        Report (CSV)
      </Button>
      <Button size="sm" variant="secondary" leadingIcon={<Printer size={13} />} loading={busy === "html"} loadingLabel="Preparing…" onClick={() => { void get("html"); }}>
        Report to print
      </Button>
      {error && <span className="mvx-admin-error" style={{ fontSize: 12 }}><Txt>{error}</Txt></span>}
    </>
  );
}

function CheckRow({ check: c, openTab, onConfirm }: { check: SecurityCheckRow; openTab: (tab: string) => void; onConfirm: () => void }) {
  const [all, setAll] = useState(false);
  const todo = c.status === "failed" || c.status === "attention" || c.status === "confirm";
  const page = c.link ? PAGES[c.link] : undefined;
  const { signInSettings } = useAuth();
  const own = todo && signInSettings ? OWN_ACCOUNT[c.key] : undefined;
  const away = todo && c.url?.startsWith("https://") ? c.url : undefined;
  const items = all ? c.items : c.items.slice(0, SHOWN);
  const total = c.items.length + (c.more ?? 0);
  return (
    <Card padding={16}>
      <section aria-label={c.title} data-check={c.key} data-status={c.status}>
        <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: 8 }}>
          <StatusBadge tone={STATUS[c.status].tone}><Txt>{STATUS[c.status].label}</Txt></StatusBadge>
          <strong><Txt>{c.title}</Txt></strong>
          {todo && <span className="mvx-admin-muted" style={{ fontSize: 12 }}><Txt>{RISK[c.risk]}</Txt></span>}
        </div>
        <p style={{ margin: "8px 0 0" }}><Txt>{c.found}</Txt></p>
        {c.confirmation?.note && <p className="mvx-admin-muted" style={{ margin: "4px 0 0" }}><Txt>{`“${c.confirmation.note}”`}</Txt></p>}
        {items.length > 0 && (
          <ul style={{ margin: "8px 0 0", padding: 0, listStyle: "none", display: "grid", gap: 4, fontSize: 13 }}>
            {items.map((i, n) => (
              <li key={`${n}:${i.label}`} style={{ overflowWrap: "anywhere" }}>
                <Txt>{i.label}</Txt> <span className="mvx-admin-muted"><Txt>{`— ${i.detail}`}</Txt></span>
              </li>
            ))}
          </ul>
        )}
        {total > SHOWN && (
          <button type="button" className="mvx-link-button" style={{ marginTop: 6 }} aria-expanded={all} onClick={() => setAll(v => !v)}>
            <Txt>{all ? "Show fewer" : `Show all ${total}`}</Txt>
          </button>
        )}
        {all && !!c.more && <p className="mvx-admin-muted" style={{ margin: "4px 0 0" }}><Txt>{`and ${c.more} more`}</Txt></p>}
        {c.fix && <p style={{ margin: "8px 0 0" }}><strong>What to do:</strong> <Txt>{c.fix}</Txt></p>}
        {((todo && !!page) || !!own || !!away || !!c.confirm_days) && (
          <div style={{ display: "flex", flexWrap: "wrap", gap: 8, marginTop: 12 }}>
            {!!c.confirm_days && (c.status === "confirm"
              ? <Button size="sm" variant="primary" onClick={onConfirm}>Confirm…</Button>
              : c.confirmation && <Button size="sm" variant="ghost" onClick={onConfirm}>Confirm again…</Button>)}
            {todo && page && <Button size="sm" variant="secondary" onClick={() => openTab(c.link!)}><Txt>{`Open ${page}`}</Txt></Button>}
            {own && <a className="mvx-button mvx-button--secondary mvx-button--sm" href={signInSettings} target="_blank" rel="noreferrer"><Txt>{own}</Txt></a>}
            {away && <a className="mvx-button mvx-button--secondary mvx-button--sm" href={away} target="_blank" rel="noreferrer"><Txt>{c.url_text || "Open"}</Txt></a>}
          </div>
        )}
      </section>
    </Card>
  );
}

/** A person's word that something was done, with the day. */
function ConfirmCheckDialog({ check, onClose, onDone }: { check: SecurityCheckRow; onClose: () => void; onDone: (page: SecurityCheckPage) => void }) {
  const [on, setOn] = useState(todayIso);
  const [note, setNote] = useState("");
  const confirm = useMutation({ mutationFn: () => api.confirmSecurityCheck(check.key, { on, note }), onSuccess: onDone });
  return (
    <Dialog open onClose={onClose} title={check.title}>
      <form style={{ display: "grid", gap: 14 }} onSubmit={(e) => { e.preventDefault(); confirm.mutate(); }}>
        <p style={{ margin: 0 }}><Txt>{check.confirm_text}</Txt></p>
        <Field label="Done on">
          <TextInput type="date" value={on} max={todayIso()} required onChange={(e) => setOn(e.target.value)} />
        </Field>
        <Field label="Note" description="Optional: what you looked at, or where it is kept. Do not write passwords or keys here.">
          <textarea className="mvx-input" style={{ height: "auto", minHeight: 76, resize: "vertical" }} rows={3} maxLength={1000} value={note} onChange={(e) => setNote(e.target.value)} />
        </Field>
        <p className="mvx-admin-muted" style={{ margin: 0 }}>
          <Txt>{`Your name and this confirmation go into the audit log. It counts for ${check.confirm_days} days, then you are asked again.`}</Txt>
        </p>
        {confirm.error && <InlineAlert tone="danger">{(confirm.error as Error).message}</InlineAlert>}
        <div style={{ display: "flex", gap: 8, justifyContent: "flex-end" }}>
          <Button type="button" variant="secondary" onClick={onClose}>Cancel</Button>
          <Button type="submit" variant="primary" loading={confirm.isPending} loadingLabel="Confirming…">Confirm</Button>
        </div>
      </form>
    </Dialog>
  );
}

/** Who looks after what: the tenant cannot see or mend the servers. */
function Responsibility({ page }: { page: SecurityCheckPage }) {
  return (
    <Card padding={16}>
      <section aria-label="Who looks after what">
        <strong>Who looks after what</strong>
        <p style={{ margin: "8px 0 0" }}>You look after the people, their roles, API tokens and what is connected here: the checks above.</p>
        <p style={{ margin: "8px 0 0" }}>
          <Txt>{page.managed_by
            ? `${page.managed_by} looks after the servers, encryption keys, certificates and backups.`
            : "Whoever runs this installation looks after the servers, encryption keys, certificates and backups. A platform administrator sees those checks on this page."}</Txt>
          {page.managed_by && page.installation_checked_at && <Txt>{` Those were last checked on ${when(page.installation_checked_at)}.`}</Txt>}
        </p>
      </section>
    </Card>
  );
}
