import { AlertCircle } from "lucide-react";
import { Button } from "./Button";

interface ErrorStateProps {
  /** What failed, as the server said it. */
  message?: string;
  /** What could not be done: "Metrics could not be loaded". */
  title?: string;
  onRetry?: () => void;
}

/** A request that failed: said where the content would be, with Retry. */
export function ErrorState({ message = "Something went wrong.", title = "This could not be loaded", onRetry }: ErrorStateProps) {
  return (
    <div className="mvx-error-state" role="alert">
      <AlertCircle size={18} className="mvx-error-state__icon" aria-hidden="true" />
      <div className="mvx-error-state__text">
        <div className="mvx-error-state__title">{title}</div>
        <div className="mvx-error-state__message">{message}</div>
      </div>
      {onRetry && (
        <Button variant="secondary" size="sm" onClick={onRetry}>
          Retry
        </Button>
      )}
    </div>
  );
}
