import { useEffect, useRef, useState } from "react";
import { Dialog } from "./Dialog";
import { Button } from "./Button";
import { setLeaveAsker, type LeaveGuard } from "../shell/leaveGuard";

/**
 * "Save changes before leaving?" — mounted once in the console. Keep editing
 * stays; Discard and leave goes; Save and leave saves every changed screen
 * and goes only when each save succeeded, else says so and stays.
 */
export function LeaveDialog() {
  const [ask, setAsk] = useState<{ dirty: LeaveGuard[]; proceed: () => void } | null>(null);
  const [saving, setSaving] = useState(false);
  const [failed, setFailed] = useState(false);

  // Keep editing gives focus back to where the person was working — the
  // last field focused outside the sidebar and any dialog — not to the
  // sidebar item that asked to leave.
  const lastWork = useRef<HTMLElement | null>(null);
  useEffect(() => {
    const onFocus = (e: FocusEvent) => {
      const t = e.target as HTMLElement | null;
      if (t && t.closest && !t.closest(".mvx-app-shell__sidebar, [role=dialog], [role=alertdialog]")) lastWork.current = t;
    };
    document.addEventListener("focusin", onFocus);
    setLeaveAsker((dirty, proceed) => { setFailed(false); setAsk({ dirty, proceed }); });
    return () => { document.removeEventListener("focusin", onFocus); setLeaveAsker(null); };
  }, []);

  if (!ask) return null;
  const close = () => {
    if (saving) return;
    setAsk(null);
    const back = lastWork.current;
    window.setTimeout(() => { if (back?.isConnected) back.focus(); }, 0);
  };
  const canSave = ask.dirty.every((g) => !!g.save);
  const what = [...new Set(ask.dirty.map((g) => g.what))].join(" and ");
  const leave = () => { const go = ask.proceed; setAsk(null); go(); };
  const saveAndLeave = async () => {
    setSaving(true);
    setFailed(false);
    const results = await Promise.all(ask.dirty.map((g) => g.save!().catch(() => false)));
    setSaving(false);
    if (results.every(Boolean)) leave();
    else setFailed(true);
  };

  return (
    <Dialog open onClose={close} title="Save changes before leaving?" width={460} locked={saving}>
      <p style={{ margin: "0 0 16px", lineHeight: 1.5 }}>
        You have unsaved changes to {what}. Choose what to do before opening another page.
      </p>
      {failed && (
        <p className="mvx-admin-error" role="alert" style={{ margin: "0 0 12px" }}>
          The changes could not be saved. Your edits are still here: keep editing, or try again.
        </p>
      )}
      <div style={{ display: "flex", gap: 8, justifyContent: "flex-end", flexWrap: "wrap" }}>
        <Button variant="secondary" onClick={close} disabled={saving} autoFocus>Keep editing</Button>
        <Button variant="dangerSecondary" onClick={leave} disabled={saving}>Discard and leave</Button>
        {canSave && (
          <Button variant="primary" onClick={() => { void saveAndLeave(); }} loading={saving} loadingLabel="Saving…">
            Save and leave
          </Button>
        )}
      </div>
    </Dialog>
  );
}
