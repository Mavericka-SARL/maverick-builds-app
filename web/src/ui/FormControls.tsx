import type React from "react";
import { useLayoutEffect, useRef } from "react";
import { TextInput } from "./TextInput";

interface TextareaProps extends React.TextareaHTMLAttributes<HTMLTextAreaElement> {
  error?: boolean;
  ref?: React.Ref<HTMLTextAreaElement>;
}

interface CheckboxProps extends Omit<React.InputHTMLAttributes<HTMLInputElement>, "type"> {
  label: React.ReactNode;
  /** Some of what it stands for is ticked, not all (a group's heading): drawn half-ticked. */
  indeterminate?: boolean;
}

interface SwitchProps {
  checked: boolean;
  onChange: (checked: boolean) => void;
  disabled?: boolean;
  "aria-label": string;
}

export function NumberInput(props: React.InputHTMLAttributes<HTMLInputElement>) {
  return <TextInput type="number" inputMode="decimal" {...props} />;
}

export function Textarea({ error, className, ...rest }: TextareaProps) {
  return (
    <textarea
      {...rest}
      className={["mvx-textarea", error ? "mvx-textarea--error" : "", className].filter(Boolean).join(" ")}
    />
  );
}

/**
 * A text box as tall as its text: it starts at rows lines and grows as lines
 * are typed or wrap, so nothing written is out of sight (no cut text). The
 * grid's notes and a record's long text use it.
 */
export function GrowingTextarea({ rows = 1, className, ...rest }: React.TextareaHTMLAttributes<HTMLTextAreaElement>) {
  const ref = useRef<HTMLTextAreaElement>(null);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    el.style.height = "auto";
    // scrollHeight leaves out the box's borders: add them, or its last line is clipped.
    el.style.height = `${el.scrollHeight + el.offsetHeight - el.clientHeight}px`;
  }, [rest.value]);
  return <textarea ref={ref} rows={rows} className={className} {...rest} />;
}

export function Checkbox({ label, className, indeterminate, ...rest }: CheckboxProps) {
  return (
    <label className={["mvx-checkbox-row", className].filter(Boolean).join(" ")}>
      <input {...rest} type="checkbox" className="mvx-checkbox"
        ref={el => { if (el) el.indeterminate = !!indeterminate; }}
        aria-checked={indeterminate ? "mixed" : undefined} />
      <span>{label}</span>
    </label>
  );
}

export function Switch({ checked, onChange, disabled, "aria-label": ariaLabel }: SwitchProps) {
  return (
    <button
      type="button"
      role="switch"
      aria-label={ariaLabel}
      aria-checked={checked}
      disabled={disabled}
      className={["mvx-switch", checked ? "mvx-switch--checked" : ""].filter(Boolean).join(" ")}
      onClick={() => onChange(!checked)}
    >
      <span className="mvx-switch__thumb" />
    </button>
  );
}

export type { CheckboxProps, SwitchProps, TextareaProps };
