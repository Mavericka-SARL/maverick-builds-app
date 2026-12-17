import { Loader2 } from "lucide-react";

interface LoadingStateProps {
  label?: string;
  /** Placeholder lines that hold the content's place while it loads. */
  lines?: number;
}

const WIDTHS = [92, 68, 84, 56];

/** Loading: placeholder lines in the content's place, and what is loading. */
export function LoadingState({ label = "Loading...", lines = 3 }: LoadingStateProps) {
  return (
    <div className="mvx-loading-state" role="status" aria-live="polite">
      {lines > 0 && (
        <div className="mvx-loading-state__lines" aria-hidden="true">
          {Array.from({ length: lines }, (_, i) => <span key={i} className="mvx-skeleton" style={{ width: `${WIDTHS[i % WIDTHS.length]}%` }} />)}
        </div>
      )}
      <div className="mvx-loading-state__label">
        <Loader2 size={14} className="mvx-loading-state__spinner" aria-hidden="true" />
        {label}
      </div>
    </div>
  );
}
