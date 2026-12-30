import { useRef, useState } from "react";
import { Calendar } from "lucide-react";
import { effectiveDateFormat, formatIsoDate, parseDateText } from "./dateSerial";

// A date field typed in the format dates are shown in: the model's date
// format (dateFormat.ts), else the browser's (browserDateFormat). The
// browser's own date field cannot be told a format: it follows the operating
// system's region, so it showed 14/01/2027 beside cards showing 12/25/2026
// (UAT 2026-12-30). Its calendar button opens the browser's picker. What is
// typed stays the field's own until it is left or Enter pressed: onCommit
// gets yyyy-mm-dd, or "" when emptied; a date not yet whole is not committed.
// live also commits a whole date as it is typed, for a dialog whose button
// waits for it (a click on a disabled button leaves no field).
export function DateInput({ value, format: modelFormat, onCommit, live, className, style, ariaLabel, ...rest }: {
  value: string; // yyyy-mm-dd or ""
  format: string;
  onCommit: (iso: string) => void;
  className?: string;
  style?: React.CSSProperties;
  ariaLabel?: string;
  live?: boolean;
} & Record<`data-${string}`, string>) {
  const [draft, setDraft] = useState<string | null>(null);
  const [bad, setBad] = useState(false);
  const picker = useRef<HTMLInputElement>(null);
  const format = effectiveDateFormat(modelFormat);
  const shown = draft ?? (value ? formatIsoDate(value, format) : "");
  const commit = () => {
    if (draft === null) return;
    const text = draft.trim();
    setDraft(null);
    if (text === "") { if (value !== "") onCommit(""); setBad(false); return; }
    const iso = parseDateText(text, format);
    if (!iso) { setBad(true); return; }
    setBad(false);
    if (iso !== value) onCommit(iso);
  };
  return (
    <span className="mvx-date-input" style={style}>
      <input type="text" className={className} aria-label={ariaLabel} {...rest} placeholder={format}
        aria-invalid={bad || undefined} title={bad ? `Type the date as ${format}` : undefined}
        value={shown} onBlur={commit}
        onChange={e => {
          setDraft(e.target.value); setBad(false);
          if (!live) return;
          const iso = e.target.value.trim() === "" ? "" : parseDateText(e.target.value, format);
          if (iso !== null && iso !== value) onCommit(iso);
        }}
        onKeyDown={e => e.key === "Enter" && commit()} />
      <button type="button" className="mvx-date-input__pick" aria-label="Choose a date" tabIndex={-1}
        onClick={() => { const el = picker.current; if (!el) return; el.value = value; try { el.showPicker(); } catch { el.focus(); } }}>
        <Calendar size={13} />
      </button>
      <input ref={picker} type="date" tabIndex={-1} aria-hidden="true" className="mvx-date-input__native"
        onChange={e => { if (e.target.value) { setDraft(null); setBad(false); onCommit(e.target.value); } }} />
    </span>
  );
}
