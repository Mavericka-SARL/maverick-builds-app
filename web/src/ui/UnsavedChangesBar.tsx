import { AlertCircle } from "lucide-react";
import { Button } from "./Button";

interface UnsavedChangesBarProps {
  onSave: () => void;
  /** Discards the staged changes. */
  onCancel: () => void;
  saveLabel?: string;
  /** The discard button's words: "Discard" (staged configuration, the
   *  target UI proposal's interaction contract). */
  cancelLabel?: string;
  /** How many changes wait: shown as "Unsaved changes: 3". */
  count?: number;
  saving?: boolean;
  /** When set, replaces the "Unsaved changes" label with this error message
   *  (e.g. after a failed save) so the failure is visible immediately —
   *  right where the user just clicked Save — rather than only after they
   *  give up and click Discard. The edits stay. */
  error?: string;
  /** Stays in view at the bottom of the page while the content scrolls. */
  sticky?: boolean;
}

export function UnsavedChangesBar({ onSave, onCancel, saveLabel = "Save changes", cancelLabel = "Discard", count, saving = false, error, sticky = false }: UnsavedChangesBarProps) {
  return (
    <div
      className={["mvx-unsaved-bar", error ? "mvx-unsaved-bar--error" : "", sticky ? "mvx-unsaved-bar--sticky" : ""].filter(Boolean).join(" ")}
      role="region"
      aria-label="Unsaved changes"
    >
      <span className="mvx-unsaved-bar__label" role={error ? "alert" : "status"}>
        <AlertCircle size={14} aria-hidden="true" />
        {error ? `${error} Your edits are still here.` : count ? `Unsaved changes: ${count}` : "Unsaved changes"}
      </span>
      <div className="mvx-unsaved-bar__actions">
        <Button variant="secondary" size="sm" onClick={onCancel} disabled={saving}>
          {cancelLabel}
        </Button>
        <Button variant="primary" size="sm" onClick={onSave} loading={saving}>
          {error ? "Retry" : saveLabel}
        </Button>
      </div>
    </div>
  );
}
