import type { ReactNode } from "react";
import { Button } from "./Button";

interface EmptyStateProps {
  /** What is empty, or (with a title) what to do about it. */
  label: string;
  /** A first-use heading: "No metrics yet". */
  title?: string;
  icon?: ReactNode;
  action?: string;
  onAction?: () => void;
}

/** Empty: what is not there yet, and the first thing to do about it. */
export function EmptyState({ label, title, icon, action, onAction }: EmptyStateProps) {
  return (
    <div className={["mvx-empty-state", title ? "mvx-empty-state--first-use" : ""].filter(Boolean).join(" ")}>
      {icon && <div className="mvx-empty-state__icon" aria-hidden="true">{icon}</div>}
      {title && <div className="mvx-empty-state__title">{title}</div>}
      <div className="mvx-empty-state__label">{label}</div>
      {action && onAction && (
        <Button variant={title ? "primary" : "secondary"} size="sm" onClick={onAction}>
          {action}
        </Button>
      )}
    </div>
  );
}
